package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jclark/satpulse/gps/app/gpsio"
	"github.com/jclark/satpulse/gps/app/ntrip"
	"github.com/jclark/satpulse/gps/app/serialpps"
	"github.com/jclark/satpulse/gps/app/stream"
	"github.com/jclark/satpulse/gps/ptime"
	"github.com/jclark/satpulse/time/internal/phcsync"
	"github.com/jclark/satpulse/time/internal/proxy"
	"github.com/jclark/satpulse/time/internal/refclock"
	"github.com/jclark/satpulse/time/internal/ts"
	"github.com/jclark/satpulse/time/lib/ntpshm"
	"github.com/jclark/satpulse/time/lib/pmc"
	"github.com/jclark/satpulse/time/lib/ptp"
	"github.com/jclark/satpulse/time/lib/ptpmsg"
	"github.com/jclark/satpulse/time/phc"
	"github.com/jclark/satpulse/time/sockrefclock"
	"github.com/pelletier/go-toml/v2"
)

const configFileEnvVar = "SATPULSE_CONFIG_FILE"

type Config struct {
	Serial     SerialConfig
	Sample     SampleConfig
	GPS        GPSConfig
	PHC        PHCConfig
	Sync       phcsync.Config
	User       []UserConfig
	Proxy      proxy.Config
	Ntrip      ntrip.Config
	Stream     stream.Config
	HTTP       []HTTPConfig
	LeapSecond LeapSecondConfig
	PTP        PTPConfig
	NTP        NTPConfig
	Log        LogConfig
}

// UserConfig describes one user with name/password credentials.
// Used by any feature that needs basic auth (currently the Ntrip
// caster); referenced from per-feature config by user name.
type UserConfig struct {
	Name     string `toml:"name" comment:"User name"`
	Password string `toml:"password" comment:"Password"`
}

type SerialConfig struct {
	Device string
	Speed  *int
	PPS    *SerialPPSConfig `toml:"pps"`
}

type SerialPPSConfig struct {
	Pin            gpsio.SerialPin `toml:"pin"`
	InvertPolarity bool            `toml:"invertPolarity"`
}

type SampleConfig struct {
	Serial SerialSampleConfig `toml:"serial"`
}

type SerialSampleConfig struct {
	PPS serialpps.Config `toml:"pps"`
}

type PHCConfig struct {
	Interface    string `toml:"interface"`
	Device       string `toml:"device"`
	Pin          *uint8 `toml:"pin"` // nil means no pin: 0 on a PHC with pins, none on a PHC without
	Channel      uint8  `toml:"channel"`
	Wait         bool   `toml:"wait"`
	ExttsLatency int64  `toml:"exttsLatency"` // in nanoseconds
}

type LeapSecondConfig struct {
	Date   toml.LocalDate `toml:"date"`
	Before uint8          `toml:"before"`
	After  uint8          `toml:"after"`
}

// PTPConfig holds the [ptp] table. Its keys other than those in
// [ptp.server] are used by satpulsed in both modes.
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

// ServerConfig holds the [ptp.server] table, which configures the PTP
// server that satpulsed runs in server mode.
type ServerConfig struct {
	UDSAddress             string   `toml:"udsAddress"`
	PTPMinorVersion        *uint8   `toml:"ptpMinorVersion"`
	ClockIdentityVersion   *uint8   `toml:"clockIdentityVersion"`
	LogSyncInterval        int8     `toml:"logSyncInterval"`
	LogAnnounceInterval    int8     `toml:"logAnnounceInterval"`
	LogMinDelayReqInterval int8     `toml:"logMinDelayReqInterval"`
	TxTimestampTimeout     *float64 `toml:"txTimestampTimeout"` // in seconds
	IngressLatency         int64    `toml:"ingressLatency"`     // in nanoseconds
	EgressLatency          int64    `toml:"egressLatency"`      // in nanoseconds
	InitialListen          bool     `toml:"initialListen"`
	AnnounceReceiptTimeout *uint8   `toml:"announceReceiptTimeout"`
}

type NTPConfig struct {
	Sock *NTPSockConfig `toml:"sock"`
	SHM  *NTPSHMConfig  `toml:"shm"`
}

type NTPSockConfig struct {
	Path string `toml:"path"`
}

type NTPSHMConfig struct {
	Segment   *uint8 `toml:"segment"`
	Precision *int8  `toml:"precision"`
}

const (
	serialSHMPrecision    int8 = -1
	serialPPSSHMPrecision int8 = -11
)

type LogConfig struct {
	Interval int    `toml:"interval"`
	Verbose  bool   `toml:"verbose"`
	Dir      string `toml:"dir"`
	Clock    bool   `toml:"clock"`  // whether to generate a clock log
	Event    bool   `toml:"event"`  // whether to generate an event log
	Packet   bool   `toml:"packet"` // whether to generate a packet log
	Track    bool   `toml:"track"`  // whether to generate a track log
}

var leapSecondDefault = LeapSecondConfig{
	Date:   toml.LocalDate{Year: 2016, Month: int(ptime.LeapSecond2016Month), Day: ptime.LeapSecond2016Day},
	Before: ptime.LeapSecond2016UTCOffBefore,
	After:  ptime.LeapSecond2016UTCOffAfter,
}

// LoadConfig loads the configuration from the first path that exists.
// It returns the config and the path of the file that was used.
func LoadConfig(paths ...string) (*Config, string, error) {
	f, err := openConfig(paths)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	cfg, err := readConfig(f)
	if err != nil {
		return nil, "", err
	}
	return cfg, f.Name(), nil
}

func openConfig(paths []string) (*os.File, error) {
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
		return nil, fmt.Errorf("no configuration files specified")
	}
	return nil, fmt.Errorf("cannot open any of the configuration files: %s", strings.Join(paths, ", "))
}

func readConfig(r io.Reader) (*Config, error) {
	cfg := defaultConfig()
	err := toml.NewDecoder(r).DisallowUnknownFields().Decode(cfg)
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

func defaultConfig() *Config {
	cfg := new(Config)
	cfg.GPS = gpsDefault
	cfg.Sample.Serial.PPS = serialpps.DefaultConfig()
	cfg.LeapSecond = leapSecondDefault
	cfg.Log.Interval = 30
	cfg.Log.Dir = "/var/log/satpulse"
	cfg.PTP.ClockAccuracy = 150
	cfg.PTP.OffsetScaledLogVariance = ptpmsg.OffsetScaledLogVarianceUnknown
	cfg.PTP.Server.LogAnnounceInterval = 1
	cfg.Sync = phcsync.DefaultConfig()
	return cfg
}

func (cfg *Config) anyHTTP(f func(HTTPConfig) bool) bool {
	return slices.ContainsFunc(cfg.HTTP, f)
}

func (cfg *Config) httpWantsSatellites() bool {
	return cfg.anyHTTP(HTTPConfig.gui) || cfg.anyHTTP(HTTPConfig.metrics)
}

// hasNtripStream reports whether any STR record will be
// synthesised at runtime -- a caster mountpoint or an RTCM
// stream.push entry -- and so needs signals-enabled and mode read
// back from the receiver to fill in STR-record fields.  Non-RTCM
// pushes omit the STR header entirely and do not need this state.
func (cfg *Config) hasNtripStream() bool {
	return len(cfg.Ntrip.Mountpoint) > 0 || hasRTCMPush(cfg)
}

func (cfg *Config) hasRTCMMSM7To4() bool {
	for i := range cfg.Ntrip.Mountpoint {
		if cfg.Ntrip.Mountpoint[i].MSM7to4 {
			return true
		}
	}
	return hasRTCMPushMSM7To4(cfg)
}

const maxExttsLatency = 1_000_000 // in nanoseconds

// Validate validates the configuration and logs warnings for deprecated options.
// It is separate from LoadConfig because the config contains logging settings.
func (cfg *Config) Validate(lg *slog.Logger) error {
	cfg.GPS.validate(lg)
	if cfg.Serial.PPS != nil {
		if cfg.Serial.PPS.Pin == 0 {
			return &configError{err: fmt.Errorf("pps.pin in the [serial] table must be specified")}
		}
		if cfg.PHC.specified() {
			return &configError{err: fmt.Errorf("pps.pin in the [serial] table cannot be used with interface or device in the [phc] table")}
		}
	}
	if cfg.PHC.Interface != "" && cfg.PHC.Device != "" {
		return &configError{err: fmt.Errorf("interface and device in the [phc] table cannot both be specified")}
	}
	if cfg.PHC.ExttsLatency < -maxExttsLatency || cfg.PHC.ExttsLatency > maxExttsLatency {
		return configErrorf("exttsLatency in the [phc] table must be between -%d and %d (exttsLatency is in nanoseconds)", maxExttsLatency, maxExttsLatency)
	}
	if err := cfg.Sample.Serial.PPS.Validate(); err != nil {
		return &configError{err: err}
	}
	// An explicitly selected method never falls back, so a pin kernel PPS
	// cannot watch here could only fail at startup.
	if cfg.Sample.Serial.PPS.Method == gpsio.PPSMethodKernel && cfg.Serial.PPS != nil {
		pins := gpsio.KernelPPSPins()
		if len(pins) == 0 {
			return &configError{err: errors.New("kernel PPS method is not available on this platform")}
		}
		if !slices.Contains(pins, cfg.Serial.PPS.Pin) {
			names := make([]string, len(pins))
			for i, p := range pins {
				names[i] = p.String()
			}
			return &configError{err: fmt.Errorf("kernel PPS method does not support %v pin; supported pins are %s", cfg.Serial.PPS.Pin, strings.Join(names, ", "))}
		}
	}
	if err := cfg.Sync.Validate(); err != nil {
		return &configError{err: err}
	}
	users, err := cfg.userSet()
	if err != nil {
		return &configError{err: err}
	}
	if err := cfg.Ntrip.Validate(users); err != nil {
		return &configError{err: err}
	}
	if err := cfg.Stream.Validate(); err != nil {
		return &configError{err: err}
	}
	if err := cfg.PTP.validate(); err != nil {
		return &configError{err: err}
	}
	return nil
}

// wiring is the pulse wiring the table describes.
func (cfg SerialPPSConfig) wiring() serialpps.Wiring {
	w := serialpps.Wiring{Pin: cfg.Pin}
	if cfg.InvertPolarity {
		w.Polarity = serialpps.PolarityAssert
	}
	return w
}

// userSet checks the top-level [[user]] table for empty or duplicate
// names and returns the set of defined user names, suitable for
// passing into sub-config validators that resolve user references.
func (cfg *Config) userSet() (map[string]struct{}, error) {
	users := make(map[string]struct{}, len(cfg.User))
	for i := range cfg.User {
		u := &cfg.User[i]
		if u.Name == "" {
			return nil, fmt.Errorf("user[%d]: name is required", i)
		}
		if _, dup := users[u.Name]; dup {
			return nil, fmt.Errorf("user: duplicate name %q", u.Name)
		}
		users[u.Name] = struct{}{}
	}
	return users, nil
}

func (cfg PHCConfig) OpenClock(ctx context.Context, lg *slog.Logger) (*ts.Clock, error) {
	if !cfg.specified() {
		return nil, nil
	}
	var clk *ts.Clock
	var err error
	lat := time.Duration(cfg.ExttsLatency)
	if cfg.Device != "" {
		clk, err = ts.OpenDeviceClock(cfg.Device, cfg.PinDesc(), lat)
	} else {
		clk, err = ts.OpenClock(ctx, lg, cfg.Interface, cfg.PinDesc(), cfg.Wait, lat)
	}
	if err != nil {
		var cfgErr *ts.ConfigError
		if errors.As(err, &cfgErr) {
			return nil, &configError{err: err}
		}
		return nil, err
	}
	return clk, nil
}

// specified reports whether the configuration names a PHC.
func (cfg PHCConfig) specified() bool {
	return cfg.Interface != "" || cfg.Device != ""
}

func (cff PHCConfig) PinDesc() ts.PinDesc {
	pd := ts.PinDesc{ChanIndex: uint32(cff.Channel)}
	if cff.Pin != nil {
		pin := uint32(*cff.Pin)
		pd.PinIndex = &pin
	}
	return pd
}

func (cfg LeapSecondConfig) leapSecond() ptime.LeapSecond {
	return ptime.LeapSecondOnDate(cfg.Date.AsTime((time.UTC)), int16(cfg.Before), int16(cfg.After))
}

func (cfg *NTPConfig) NewRefClock(lg *slog.Logger) (refclock.RefClock, error) {
	if cfg.Sock == nil || cfg.Sock.Path == "" {
		return nil, nil
	}
	rc, err := sockrefclock.New(cfg.Sock.Path)
	if err != nil {
		return nil, err
	}
	return refclock.NewLoggingSockRefClock(lg, rc), nil
}

// NewSHMWriter attaches to the configured NTP SHM segment.
func (cfg *NTPConfig) NewSHMWriter(lg *slog.Logger) (*ntpshm.Writer, error) {
	if cfg.SHM == nil || cfg.SHM.Segment == nil {
		return nil, nil
	}
	segment := *cfg.SHM.Segment
	w, a, err := ntpshm.New(segment)
	if err != nil {
		return nil, fmt.Errorf("attach NTP SHM segment %d: %w", segment, err)
	}
	lg.Info("attached to NTP SHM segment", "segment", a.Segment, "key", fmt.Sprintf("0x%x", a.Key))
	return w, nil
}

func (cfg *Config) shmFixedPrecision() *int8 {
	if cfg.NTP.SHM != nil && cfg.NTP.SHM.Precision != nil {
		return cfg.NTP.SHM.Precision
	}
	if cfg.Serial.PPS != nil {
		p := serialPPSSHMPrecision
		return &p
	}
	if !cfg.PHC.specified() {
		p := serialSHMPrecision
		return &p
	}
	return nil
}

const (
	defaultPriority = 128

	defaultTxTimestampTimeout     = 0.01 // 10 ms (ptp4l 4.x default)
	defaultSlowTxTimestampTimeout = 0.1  // 100 ms (CM4/CM5 MDIO PHY)

	minLogInterval = -7
	maxLogInterval = 7
	maxLatencyNS   = 10_000_000 // 10 ms

	defaultAnnounceReceiptTimeout = 3
	minAnnounceReceiptTimeout     = 2
)

// validate checks the [ptp] table's values, in both modes.
func (cfg *PTPConfig) validate() error {
	ptp4l := cfg.PTP4L != nil && cfg.PTP4L.UDSAddress != ""
	if ptp4l && cfg.Server.UDSAddress != "" {
		return fmt.Errorf("ptp.ptp4l.udsAddress and ptp.server.udsAddress cannot both be specified")
	}
	if ptp4l && (cfg.Priority1 != nil || cfg.Priority2 != nil || cfg.ClockIdentity != nil) {
		return fmt.Errorf("ptp.priority1, ptp.priority2 and ptp.clockIdentity cannot be used with ptp.ptp4l")
	}
	if cfg.MajorSdoID > 0x0f {
		return fmt.Errorf("ptp.majorSdoId must be between 0 and 15, got %d", cfg.MajorSdoID)
	}
	return cfg.Server.validate()
}

func (cfg *ServerConfig) validate() error {
	if cfg.PTPMinorVersion != nil && *cfg.PTPMinorVersion > 1 {
		return fmt.Errorf("ptp.server.ptpMinorVersion must be 0 or 1, got %d", *cfg.PTPMinorVersion)
	}
	if cfg.ClockIdentityVersion != nil && *cfg.ClockIdentityVersion > 1 {
		return fmt.Errorf("ptp.server.clockIdentityVersion must be 0 or 1, got %d", *cfg.ClockIdentityVersion)
	}
	for _, v := range []struct {
		name string
		val  int8
	}{
		{"logSyncInterval", cfg.LogSyncInterval},
		{"logAnnounceInterval", cfg.LogAnnounceInterval},
		{"logMinDelayReqInterval", cfg.LogMinDelayReqInterval},
	} {
		if v.val < minLogInterval || v.val > maxLogInterval {
			return fmt.Errorf("ptp.server.%s must be between %d and %d, got %d", v.name, minLogInterval, maxLogInterval, v.val)
		}
	}
	if t := cfg.TxTimestampTimeout; t != nil {
		if math.IsNaN(*t) || math.IsInf(*t, 0) || *t <= 0 {
			return fmt.Errorf("ptp.server.txTimestampTimeout must be positive, got %v", *t)
		}
		if err := cfg.checkTxTimestampTimeout(secondsToDuration(*t)); err != nil {
			return err
		}
	}
	if cfg.IngressLatency < -maxLatencyNS || cfg.IngressLatency > maxLatencyNS {
		return fmt.Errorf("ptp.server.ingressLatency must be between -%d and %d ns", maxLatencyNS, maxLatencyNS)
	}
	if cfg.EgressLatency < -maxLatencyNS || cfg.EgressLatency > maxLatencyNS {
		return fmt.Errorf("ptp.server.egressLatency must be between -%d and %d ns", maxLatencyNS, maxLatencyNS)
	}
	if t := cfg.AnnounceReceiptTimeout; t != nil && *t < minAnnounceReceiptTimeout {
		return fmt.Errorf("ptp.server.announceReceiptTimeout must be between %d and 255, got %d", minAnnounceReceiptTimeout, *t)
	}
	return nil
}

// checkTxTimestampTimeout checks that d, explicit or defaulted, is positive
// and shorter than the Sync interval.
func (cfg *ServerConfig) checkTxTimestampTimeout(d time.Duration) error {
	syncInterval := ptp.LogIntervalDuration(cfg.LogSyncInterval)
	if d <= 0 || d >= syncInterval {
		return fmt.Errorf("ptp.server.txTimestampTimeout (%v) must be positive and shorter than the sync interval (%v)", d, syncInterval)
	}
	return nil
}

func secondsToDuration(s float64) time.Duration {
	return time.Duration(math.Round(s * float64(time.Second)))
}

// UDSAddress returns the management socket of the PTP server that satpulsed
// updates in normal mode (ptp4l or satpulsed in server mode), or "" if there
// is none.
func (cfg *PTPConfig) UDSAddress() string {
	if cfg.PTP4L != nil && cfg.PTP4L.UDSAddress != "" {
		return cfg.PTP4L.UDSAddress
	}
	return cfg.Server.UDSAddress
}

// NewClient returns a management client for the PTP server's socket, or nil
// if there is none.
func (cfg *PTPConfig) NewClient() (*pmc.Client, error) {
	uds := cfg.UDSAddress()
	if uds == "" {
		return nil, nil
	}
	cc := pmc.NewClientConfig()
	cc.RemoteSocketPath = uds
	cl, err := pmc.NewClient(cc)
	if err != nil {
		return nil, err
	}
	cl.DomainNumber = cfg.DomainNumber
	cl.MajorSdoID = cfg.MajorSdoID
	cl.MinorSdoID = cfg.MinorSdoID
	return cl, nil
}

// ClockQuality returns the PTP ClockQuality for when the clock is in sync.
func (cfg *PTPConfig) ClockQuality() (ptpmsg.ClockQuality, error) {
	acc := ptpmsg.DurationToClockAccuracy(time.Duration(cfg.ClockAccuracy) * time.Nanosecond)
	if acc == 0 {
		return ptpmsg.ClockQuality{}, configErrorf("ptp.clockAccuracy %d ns: out of range", cfg.ClockAccuracy)
	}
	oslv := cfg.OffsetScaledLogVariance
	if cfg.AllanDeviation != 0 {
		if cfg.OffsetScaledLogVariance != ptpmsg.OffsetScaledLogVarianceUnknown {
			return ptpmsg.ClockQuality{}, configErrorf("ptp: cannot specify both offsetScaledLogVariance and allanDeviation")
		}
		oslv = ptpmsg.AdevToOffsetScaledLogVariance(cfg.AllanDeviation, 1.0)
	}
	return ptpmsg.ClockQuality{
		ClockClass:              ptpmsg.ClockClassSyncPrimaryRef,
		ClockAccuracy:           acc,
		OffsetScaledLogVariance: oslv,
	}, nil
}

// validatePTPServer checks the settings that server mode requires.
func (cfg *Config) validatePTPServer() error {
	if cfg.PHC.Interface == "" {
		return configErrorf("phc.interface must be specified in PTP server mode")
	}
	if cfg.PTP.Server.UDSAddress == "" {
		return configErrorf("ptp.server.udsAddress must be specified in PTP server mode")
	}
	if id := cfg.PTP.ClockIdentity; id != nil && *id == ptpmsg.AnyClockIdentity() {
		return configErrorf("ptp.clockIdentity %s is reserved to designate all PTP Instances", id)
	}
	return cfg.PTP.checkSdoIDDomain()
}

// checkSdoIDDomain checks that the sdoId (majorSdoId and minorSdoId) and
// domainNumber are a combination that IEEE 1588-2019 Table 2 permits for PTP
// over UDP; the others are reserved or for other uses.
func (cfg *PTPConfig) checkSdoIDDomain() error {
	sdoID := cfg.sdoID()
	if sdoID == 0 {
		if cfg.DomainNumber > 127 {
			return configErrorf("ptp.domainNumber must be between 0 and 127 when majorSdoId and minorSdoId are 0, got %d", cfg.DomainNumber)
		}
		return nil
	}
	if sdoID != 0x100 && (sdoID < 0x300 || sdoID > 0xffe) {
		return configErrorf("sdoId 0x%03x (ptp.majorSdoId %d, ptp.minorSdoId %d) is reserved or not permitted for PTP over UDP", sdoID, cfg.MajorSdoID, cfg.MinorSdoID)
	}
	if cfg.DomainNumber < 128 || cfg.DomainNumber > 239 {
		return configErrorf("ptp.domainNumber must be between 128 and 239 with sdoId 0x%03x, got %d", sdoID, cfg.DomainNumber)
	}
	return nil
}

func (cfg *PTPConfig) sdoID() uint16 {
	return uint16(cfg.MajorSdoID)<<8 | uint16(cfg.MinorSdoID)
}

// clockIdentityExt is the final 2 octets of a clockIdentity derived from a
// 6-byte MAC address under IEEE 1588-2019: "SP", for SatPulse.
var clockIdentityExt = [2]byte{'S', 'P'}

// ptpServerSettings holds the settings server mode runs with, after
// applying hardware-dependent defaults.
type ptpServerSettings struct {
	Instance                 ptp.Config
	TxTimestampTimeout       time.Duration
	PTPMinorVersionReason    string
	TxTimestampTimeoutReason string
}

// ptpServerSettings applies the hardware-dependent defaults to the
// configuration, from the interface's driver flags and MAC address.
func (cfg *Config) ptpServerSettings(driverFlags phc.DriverFlags, mac []byte) (*ptpServerSettings, error) {
	pc := &cfg.PTP
	srv := &pc.Server
	res := &ptpServerSettings{
		Instance: ptp.Config{
			DomainNumber:           pc.DomainNumber,
			MajorSdoID:             pc.MajorSdoID,
			MinorSdoID:             pc.MinorSdoID,
			Priority1:              defaultPriority,
			Priority2:              defaultPriority,
			LogSyncInterval:        srv.LogSyncInterval,
			LogAnnounceInterval:    srv.LogAnnounceInterval,
			LogMinDelayReqInterval: srv.LogMinDelayReqInterval,
			IngressLatency:         time.Duration(srv.IngressLatency),
			EgressLatency:          time.Duration(srv.EgressLatency),
			InitialListen:          srv.InitialListen,
			AnnounceReceiptTimeout: defaultAnnounceReceiptTimeout,
		},
	}
	inst := &res.Instance
	if srv.AnnounceReceiptTimeout != nil {
		inst.AnnounceReceiptTimeout = *srv.AnnounceReceiptTimeout
	}
	if pc.Priority1 != nil {
		inst.Priority1 = *pc.Priority1
	}
	if pc.Priority2 != nil {
		inst.Priority2 = *pc.Priority2
	}
	if srv.PTPMinorVersion != nil {
		inst.PTPMinorVersion, res.PTPMinorVersionReason = *srv.PTPMinorVersion, "configured"
	} else if driverFlags&phc.DriverNoPTPv21 != 0 {
		inst.PTPMinorVersion, res.PTPMinorVersionReason = 0, "hardware does not timestamp PTPv2.1"
	} else {
		inst.PTPMinorVersion, res.PTPMinorVersionReason = 1, "default"
	}
	// In PTPv2.0 the majorSdoId nibble was transportSpecific and the
	// minorSdoId octet was reserved.
	if inst.PTPMinorVersion == 0 && pc.sdoID() != 0 {
		return nil, configErrorf("ptp.majorSdoId and ptp.minorSdoId must be 0 with PTPv2.0 (ptp.server.ptpMinorVersion 0: %s)", res.PTPMinorVersionReason)
	}
	if pc.ClockIdentity != nil && !pc.ClockIdentity.IsZero() {
		inst.ClockIdentity = *pc.ClockIdentity
	} else {
		version := inst.PTPMinorVersion
		if srv.ClockIdentityVersion != nil {
			version = *srv.ClockIdentityVersion
		}
		var id ptpmsg.ClockIdentity
		var err error
		if version == 0 {
			id, err = ptpmsg.ClockIdentityFromMAC(mac)
		} else {
			id, err = ptpmsg.ClockIdentityFromNUI(mac, clockIdentityExt)
		}
		if err != nil {
			return nil, configErrorf("cannot derive ptp.clockIdentity from the MAC address of interface %s (%v); set ptp.clockIdentity", cfg.PHC.Interface, err)
		}
		inst.ClockIdentity = id
	}
	txTimeout, reason := defaultTxTimestampTimeout, "default"
	if srv.TxTimestampTimeout != nil {
		txTimeout, reason = *srv.TxTimestampTimeout, "configured"
	} else if driverFlags&phc.DriverSlowTxTS != 0 {
		txTimeout, reason = defaultSlowTxTimestampTimeout, "hardware has slow TX timestamps"
	}
	res.TxTimestampTimeout, res.TxTimestampTimeoutReason = secondsToDuration(txTimeout), reason
	if err := srv.checkTxTimestampTimeout(res.TxTimestampTimeout); err != nil {
		return nil, &configError{err: err}
	}
	return res, nil
}

// ClockPath returns the path for the clock log file.
// phcPath is the path to the PHC device (e.g. /dev/ptp0)
func (cfg *LogConfig) ClockPath(phcPath, ext string) string {
	return cfg.path(cfg.Clock, "clock", phcPath, ext)
}

func (cfg *LogConfig) EventPath(serialPath, ext string) string {
	return cfg.path(cfg.Event, "event", serialPath, ext)
}

func (cfg *LogConfig) PacketPath(serialPath, ext string) string {
	return cfg.path(cfg.Packet, "packet", serialPath, ext)
}

func (cfg *LogConfig) TrackPath(serialPath, ext string) string {
	return cfg.path(cfg.Track, "track", serialPath, ext)
}

func (cfg *LogConfig) path(enable bool, kind, devPath, ext string) string {
	if !enable {
		return ""
	}
	return filepath.Join(cfg.Dir, kind+"."+filepath.Base(devPath)+ext)
}
