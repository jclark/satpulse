package ptpd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"github.com/jclark/satpulse/time/lib/pmc"
	"github.com/jclark/satpulse/time/lib/ptpmsg"
	"github.com/jclark/satpulse/time/phc"
	"github.com/pelletier/go-toml/v2"
)

// PTPConfig holds the [ptp] table of satpulse.toml, which satpulsed and
// satpulseptpd share.
type PTPConfig struct {
	ClockAccuracy           int64                 `toml:"clockAccuracy"`
	OffsetScaledLogVariance uint16                `toml:"offsetScaledLogVariance"`
	AllanDeviation          float64               `toml:"allanDeviation"`
	DomainNumber            uint8                 `toml:"domainNumber"`
	MajorSdoID              uint8                 `toml:"majorSdoId"`
	MinorSdoID              uint8                 `toml:"minorSdoId"`
	Priority1               *uint8                `toml:"priority1"`
	Priority2               *uint8                `toml:"priority2"`
	ClockIdentity           *ptpmsg.ClockIdentity `toml:"clockIdentity"`
	PTP4L                   *PTP4LConfig          `toml:"ptp4l"`
	Server                  ServerConfig          `toml:"server"`
}

type PTP4LConfig struct {
	UDSAddress string `toml:"udsAddress"`
}

// ServerConfig holds the [ptp.server] table, which configures satpulseptpd.
type ServerConfig struct {
	UDSAddress             string   `toml:"udsAddress"`
	PTPMinorVersion        *uint8   `toml:"ptpMinorVersion"`
	LogSyncInterval        int8     `toml:"logSyncInterval"`
	LogAnnounceInterval    int8     `toml:"logAnnounceInterval"`
	LogMinDelayReqInterval int8     `toml:"logMinDelayReqInterval"`
	TxTimestampTimeout     *float64 `toml:"txTimestampTimeout"` // in seconds
	IngressLatency         int64    `toml:"ingressLatency"`     // in nanoseconds
	EgressLatency          int64    `toml:"egressLatency"`      // in nanoseconds
}

const (
	defaultPriority = 128

	defaultTxTimestampTimeout     = 0.01 // 10 ms (ptp4l 4.x default)
	defaultSlowTxTimestampTimeout = 0.1  // 100 ms (CM4/CM5 MDIO PHY)

	minLogInterval = -7
	maxLogInterval = 7
	maxLatencyNS   = 10_000_000 // 10 ms
)

// DefaultPTPConfig returns a PTPConfig with the default values.
func DefaultPTPConfig() PTPConfig {
	return PTPConfig{
		ClockAccuracy:           150,
		OffsetScaledLogVariance: ptpmsg.OffsetScaledLogVarianceUnknown,
		Server:                  ServerConfig{LogAnnounceInterval: 1},
	}
}

// Validate checks the [ptp] table for errors that do not depend on the
// hardware.
func (c *PTPConfig) Validate() error {
	ptp4l := c.PTP4L != nil && c.PTP4L.UDSAddress != ""
	if ptp4l && c.Server.Enabled() {
		return fmt.Errorf("ptp.ptp4l.udsAddress and ptp.server.udsAddress cannot both be specified")
	}
	if ptp4l && (c.Priority1 != nil || c.Priority2 != nil || c.ClockIdentity != nil) {
		return fmt.Errorf("ptp.priority1, ptp.priority2 and ptp.clockIdentity cannot be used with ptp.ptp4l")
	}
	if c.MajorSdoID > 0x0f {
		return fmt.Errorf("ptp.majorSdoId must be between 0 and 15, got %d", c.MajorSdoID)
	}
	if c.Server.Enabled() {
		return c.Server.validate()
	}
	return nil
}

// Enabled reports whether satpulseptpd is configured.
func (c *ServerConfig) Enabled() bool {
	return c.UDSAddress != ""
}

func (c *ServerConfig) validate() error {
	if c.PTPMinorVersion != nil && *c.PTPMinorVersion > 1 {
		return fmt.Errorf("ptp.server.ptpMinorVersion must be 0 or 1, got %d", *c.PTPMinorVersion)
	}
	for _, v := range []struct {
		name string
		val  int8
	}{
		{"logSyncInterval", c.LogSyncInterval},
		{"logAnnounceInterval", c.LogAnnounceInterval},
		{"logMinDelayReqInterval", c.LogMinDelayReqInterval},
	} {
		if v.val < minLogInterval || v.val > maxLogInterval {
			return fmt.Errorf("ptp.server.%s must be between %d and %d, got %d", v.name, minLogInterval, maxLogInterval, v.val)
		}
	}
	if t := c.TxTimestampTimeout; t != nil {
		if math.IsNaN(*t) || math.IsInf(*t, 0) || *t <= 0 {
			return fmt.Errorf("ptp.server.txTimestampTimeout must be positive, got %v", *t)
		}
		d := time.Duration(math.Round(*t * float64(time.Second)))
		syncInterval := logIntervalDuration(c.LogSyncInterval)
		if d <= 0 || d >= syncInterval {
			return fmt.Errorf("ptp.server.txTimestampTimeout (%v) must be positive and shorter than the sync interval (%v)", d, syncInterval)
		}
	}
	if c.IngressLatency < -maxLatencyNS || c.IngressLatency > maxLatencyNS {
		return fmt.Errorf("ptp.server.ingressLatency must be between -%d and %d ns", maxLatencyNS, maxLatencyNS)
	}
	if c.EgressLatency < -maxLatencyNS || c.EgressLatency > maxLatencyNS {
		return fmt.Errorf("ptp.server.egressLatency must be between -%d and %d ns", maxLatencyNS, maxLatencyNS)
	}
	return nil
}

// UDSAddress returns the management socket of the PTP server that satpulsed
// updates (ptp4l or satpulseptpd), or "" if there is none.
func (c *PTPConfig) UDSAddress() string {
	if c.PTP4L != nil && c.PTP4L.UDSAddress != "" {
		return c.PTP4L.UDSAddress
	}
	return c.Server.UDSAddress
}

// NewClient returns a management client for the PTP server's socket, or nil
// if there is none.
func (c *PTPConfig) NewClient() (*pmc.Client, error) {
	uds := c.UDSAddress()
	if uds == "" {
		return nil, nil
	}
	cc := pmc.NewClientConfig()
	cc.RemoteSocketPath = uds
	cl, err := pmc.NewClient(cc)
	if err != nil {
		return nil, err
	}
	cl.DomainNumber = c.DomainNumber
	cl.MajorSdoID = c.MajorSdoID
	cl.MinorSdoID = c.MinorSdoID
	return cl, nil
}

// ClockQuality returns the PTP ClockQuality for when the clock is in sync.
func (c *PTPConfig) ClockQuality() (ptpmsg.ClockQuality, error) {
	acc := ptpmsg.DurationToClockAccuracy(time.Duration(c.ClockAccuracy) * time.Nanosecond)
	if acc == 0 {
		return ptpmsg.ClockQuality{}, fmt.Errorf("ptp.clockAccuracy %d ns: out of range", c.ClockAccuracy)
	}
	oslv := c.OffsetScaledLogVariance
	if c.AllanDeviation != 0 {
		if c.OffsetScaledLogVariance != ptpmsg.OffsetScaledLogVarianceUnknown {
			return ptpmsg.ClockQuality{}, fmt.Errorf("ptp: cannot specify both offsetScaledLogVariance and allanDeviation")
		}
		oslv = ptpmsg.AdevToOffsetScaledLogVariance(c.AllanDeviation, 1.0)
	}
	return ptpmsg.ClockQuality{
		ClockClass:              ptpmsg.ClockClassSyncPrimaryRef,
		ClockAccuracy:           acc,
		OffsetScaledLogVariance: oslv,
	}, nil
}

// FileConfig holds the parts of satpulse.toml that satpulseptpd uses.
type FileConfig struct {
	Interface string
	Wait      bool
	Verbose   bool
	PTP       PTPConfig
}

// ResolvedConfig holds the settings the Server runs with, after applying
// hardware-dependent defaults.
type ResolvedConfig struct {
	Interface              string
	UDSAddress             string
	PTPMinorVersion        uint8
	PTPMinorVersionReason  string
	DomainNumber           uint8
	MajorSdoID             uint8
	MinorSdoID             uint8
	Priority1              uint8
	Priority2              uint8
	ClockIdentity          ptpmsg.ClockIdentity
	LogSyncInterval        int8
	LogAnnounceInterval    int8
	LogMinDelayReqInterval int8
	SyncInterval           time.Duration
	AnnounceInterval       time.Duration
	TxTimestampTimeout     time.Duration
	TxTimeoutReason        string
	IngressLatency         time.Duration
	EgressLatency          time.Duration
}

// ConfigError indicates an invalid configuration.
type ConfigError struct {
	err error
}

func (e *ConfigError) Error() string { return e.err.Error() }
func (e *ConfigError) Unwrap() error { return e.err }

func configErrorf(format string, args ...any) *ConfigError {
	return &ConfigError{err: fmt.Errorf(format, args...)}
}

// LoadFileConfig loads satpulseptpd's configuration from the first existing
// path in paths, as satpulsed does, returning the config and the path that
// was opened.
func LoadFileConfig(paths ...string) (*FileConfig, string, error) {
	f, err := openFirst(paths)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	cfg, err := ReadFileConfig(f)
	if err != nil {
		return nil, "", err
	}
	return cfg, f.Name(), nil
}

func openFirst(paths []string) (*os.File, error) {
	for _, path := range paths {
		f, err := os.Open(path)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, os.ErrNotExist) || len(paths) == 1 {
			return nil, err
		}
	}
	if len(paths) == 0 {
		return nil, configErrorf("no configuration files specified")
	}
	return nil, fmt.Errorf("cannot open any of the configuration files: %s", strings.Join(paths, ", "))
}

// ReadFileConfig parses satpulse.toml from r for satpulseptpd. The [ptp]
// table is decoded strictly, as satpulsed decodes it; the [phc] and [log]
// tables are decoded only for the keys satpulseptpd uses, and other tables
// are ignored.
func ReadFileConfig(r io.Reader) (*FileConfig, error) {
	var file struct {
		PHC struct {
			Interface string `toml:"interface"`
			Wait      bool   `toml:"wait"`
		} `toml:"phc"`
		Log struct {
			Verbose bool `toml:"verbose"`
		} `toml:"log"`
		PTP map[string]any `toml:"ptp"`
	}
	if err := toml.NewDecoder(r).Decode(&file); err != nil {
		return nil, &ConfigError{err: err}
	}
	cfg := &FileConfig{
		Interface: file.PHC.Interface,
		Wait:      file.PHC.Wait,
		Verbose:   file.Log.Verbose,
		PTP:       DefaultPTPConfig(),
	}
	if file.PTP != nil {
		b, err := toml.Marshal(file.PTP)
		if err != nil {
			return nil, err
		}
		if err := toml.NewDecoder(bytes.NewReader(b)).DisallowUnknownFields().Decode(&cfg.PTP); err != nil {
			return nil, &ConfigError{err: fmt.Errorf("ptp: %w", err)}
		}
	}
	return cfg, nil
}

// Resolve validates cfg and applies hardware-dependent defaults, from the
// interface's driver flags and MAC address.
func (cfg *FileConfig) Resolve(driverFlags phc.DriverFlags, mac []byte) (*ResolvedConfig, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	pc := &cfg.PTP
	srv := &pc.Server
	res := &ResolvedConfig{
		Interface:              cfg.Interface,
		UDSAddress:             srv.UDSAddress,
		DomainNumber:           pc.DomainNumber,
		MajorSdoID:             pc.MajorSdoID,
		MinorSdoID:             pc.MinorSdoID,
		Priority1:              defaultPriority,
		Priority2:              defaultPriority,
		LogSyncInterval:        srv.LogSyncInterval,
		LogAnnounceInterval:    srv.LogAnnounceInterval,
		LogMinDelayReqInterval: srv.LogMinDelayReqInterval,
		SyncInterval:           logIntervalDuration(srv.LogSyncInterval),
		AnnounceInterval:       logIntervalDuration(srv.LogAnnounceInterval),
		IngressLatency:         time.Duration(srv.IngressLatency),
		EgressLatency:          time.Duration(srv.EgressLatency),
	}
	if pc.ClockIdentity != nil && !pc.ClockIdentity.IsZero() {
		res.ClockIdentity = *pc.ClockIdentity
	} else {
		id, err := ptpmsg.ClockIdentityFromMAC(mac)
		if err != nil {
			return nil, fmt.Errorf("deriving clockIdentity from interface %s MAC: %w", cfg.Interface, err)
		}
		res.ClockIdentity = id
	}
	if pc.Priority1 != nil {
		res.Priority1 = *pc.Priority1
	}
	if pc.Priority2 != nil {
		res.Priority2 = *pc.Priority2
	}
	if srv.PTPMinorVersion != nil {
		res.PTPMinorVersion, res.PTPMinorVersionReason = *srv.PTPMinorVersion, "configured"
	} else if driverFlags&phc.DriverNoPTPv21 != 0 {
		res.PTPMinorVersion, res.PTPMinorVersionReason = 0, "hardware does not timestamp PTPv2.1"
	} else {
		res.PTPMinorVersion, res.PTPMinorVersionReason = 1, "default"
	}
	txTimeout := defaultTxTimestampTimeout
	res.TxTimeoutReason = "default"
	if srv.TxTimestampTimeout != nil {
		txTimeout, res.TxTimeoutReason = *srv.TxTimestampTimeout, "configured"
	} else if driverFlags&phc.DriverSlowTxTS != 0 {
		txTimeout, res.TxTimeoutReason = defaultSlowTxTimestampTimeout, "hardware has slow TX timestamps"
	}
	res.TxTimestampTimeout = time.Duration(math.Round(txTimeout * float64(time.Second)))
	if res.TxTimestampTimeout <= 0 || res.TxTimestampTimeout >= res.SyncInterval {
		return nil, configErrorf("ptp.server.txTimestampTimeout (%v) must be positive and shorter than the sync interval (%v)", res.TxTimestampTimeout, res.SyncInterval)
	}
	return res, nil
}

func (cfg *FileConfig) validate() error {
	if cfg.Interface == "" {
		return configErrorf("phc.interface must be specified")
	}
	if !cfg.PTP.Server.Enabled() {
		return configErrorf("ptp.server.udsAddress must be specified")
	}
	if err := cfg.PTP.Validate(); err != nil {
		return &ConfigError{err: err}
	}
	return nil
}

func logIntervalDuration(logInterval int8) time.Duration {
	if logInterval >= 0 {
		return time.Second << uint(logInterval)
	}
	return time.Second >> uint(-logInterval)
}
