package lab

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jclark/satpulse/gps/app/cmd"
	"github.com/pelletier/go-toml/v2"
)

// Config holds the TOML configuration for satpulselab.
type Config struct {
	PHC     PHCConfig       `toml:"phc"`
	Channel []ChannelConfig `toml:"channel"`
	Sensor  []SensorConfig  `toml:"sensor"`
	HTTP    HTTPConfig      `toml:"http"`
	Log     LogConfig       `toml:"log"`
}

// PHCConfig selects the PTP hardware clock and the preferred sensor for its clock.
type PHCConfig struct {
	Device    string `toml:"device"`
	Interface string `toml:"interface"`
	Subnano   *bool  `toml:"subnano"`
	Sensor    string `toml:"sensor"`
}

// ChannelConfig describes one external timestamp channel of the PHC.
type ChannelConfig struct {
	Name       string           `toml:"name"`
	PHC        ChannelPHCConfig `toml:"phc"`
	Oscillator bool             `toml:"oscillator"`
	Sensor     string           `toml:"sensor"`
	Serial     *SerialConfig    `toml:"serial"`
	TCP        *TCPConfig       `toml:"tcp"`
	GPS        GPSConfig        `toml:"gps"`
}

// ChannelPHCConfig selects the PHC external timestamp channel and optional pin.
type ChannelPHCConfig struct {
	Index *uint32 `toml:"index"`
	Pin   *uint32 `toml:"pin"`
}

// SerialConfig selects an owned serial port for a channel's GNSS receiver.
type SerialConfig struct {
	Device string `toml:"device"`
	Speed  *int   `toml:"speed"`
}

// TCPConfig selects a read-only satpulsed TCP proxy for a channel's GNSS receiver.
type TCPConfig struct {
	Address string `toml:"address"`
}

// SensorConfig describes a named sensor on disk (sysfs file or IIO/hwmon directory).
type SensorConfig struct {
	Name string `toml:"name"`
	Path string `toml:"path"`
}

// HTTPConfig configures the optional HTTP server.
type HTTPConfig struct {
	Listen string `toml:"listen"`
	// History is how many seconds of records are kept in memory for clients.
	History *int `toml:"history"`
}

// LogConfig configures output files and logging.
type LogConfig struct {
	Dir     string `toml:"dir"`
	Name    string `toml:"name"`
	Verbose bool   `toml:"verbose"`
}

const (
	defaultLogDir      = "/var/log/satpulselab"
	defaultHTTPHistory = 24 * time.Hour
)

// LoadConfig loads the configuration from the first path that exists.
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
	for _, p := range paths {
		f, err := os.Open(p)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, os.ErrNotExist) || len(paths) == 1 {
			return nil, err
		}
	}
	if len(paths) == 0 {
		return nil, errors.New("no configuration files specified")
	}
	return nil, fmt.Errorf("cannot open any of the configuration files: %s", strings.Join(paths, ", "))
}

func readConfig(r io.Reader) (*Config, error) {
	cfg := defaultConfig()
	if err := toml.NewDecoder(r).DisallowUnknownFields().Decode(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

func defaultConfig() *Config {
	return &Config{
		Log: LogConfig{Dir: defaultLogDir},
	}
}

// Validate checks the configuration for structural and semantic errors.
func (cfg *Config) Validate() error {
	if cfg.PHC.Device == "" && cfg.PHC.Interface == "" {
		return configErrorf("[phc]: must specify either device or interface")
	}
	if cfg.PHC.Device != "" && cfg.PHC.Interface != "" {
		return configErrorf("[phc]: device and interface cannot both be specified")
	}
	sensors := make(map[string]struct{}, len(cfg.Sensor))
	for i := range cfg.Sensor {
		sc := &cfg.Sensor[i]
		if sc.Name == "" {
			return configErrorf("sensor[%d]: name is required", i)
		}
		if sc.Path == "" {
			return configErrorf("sensor %q: path is required", sc.Name)
		}
		if _, dup := sensors[sc.Name]; dup {
			return configErrorf("sensor: duplicate name %q", sc.Name)
		}
		sensors[sc.Name] = struct{}{}
	}
	if cfg.PHC.Sensor != "" {
		if _, ok := sensors[cfg.PHC.Sensor]; !ok {
			return configErrorf("[phc]: unknown sensor %q", cfg.PHC.Sensor)
		}
	}
	if len(cfg.Channel) == 0 {
		return configErrorf("at least one [[channel]] must be configured")
	}
	chanNames := make(map[string]struct{}, len(cfg.Channel))
	serialDevs := make(map[string]struct{})
	for i := range cfg.Channel {
		ch := &cfg.Channel[i]
		if ch.Name == "" {
			return configErrorf("channel[%d]: name is required", i)
		}
		if _, dup := chanNames[ch.Name]; dup {
			return configErrorf("channel: duplicate name %q", ch.Name)
		}
		chanNames[ch.Name] = struct{}{}
		if ch.PHC.Index == nil && ch.PHC.Pin == nil {
			return configErrorf("channel %q: must specify phc.index or phc.pin", ch.Name)
		}
		if ch.Sensor != "" {
			if _, ok := sensors[ch.Sensor]; !ok {
				return configErrorf("channel %q: unknown sensor %q", ch.Name, ch.Sensor)
			}
		}
		if ch.Serial != nil && ch.TCP != nil {
			return configErrorf("channel %q: serial and tcp cannot both be specified", ch.Name)
		}
		if ch.Serial != nil {
			if ch.Serial.Device == "" {
				return configErrorf("channel %q: serial.device is required", ch.Name)
			}
			if _, dup := serialDevs[ch.Serial.Device]; dup {
				return configErrorf("channel %q: duplicate serial.device %q", ch.Name, ch.Serial.Device)
			}
			serialDevs[ch.Serial.Device] = struct{}{}
		}
		if ch.TCP != nil && ch.TCP.Address == "" {
			return configErrorf("channel %q: tcp.address is required", ch.Name)
		}
		if ch.GPS.Config && ch.Serial == nil {
			return configErrorf("channel %q: gps.config requires serial (cannot configure a tcp proxy or channel without receiver)", ch.Name)
		}
		if _, err := cmd.ResolveVendors(ch.GPS.Vendor); err != nil {
			return configErrorf("channel %q: %w", ch.Name, err)
		}
		if ch.GPS.Config {
			if _, err := ch.GPS.target(); err != nil {
				return configErrorf("channel %q: %w", ch.Name, err)
			}
		}
	}
	if cfg.HTTP.History != nil && *cfg.HTTP.History < 0 {
		return configErrorf("[http]: history must be non-negative")
	}
	if cfg.Log.Dir == "" {
		return configErrorf("[log]: dir must not be empty")
	}
	return nil
}

// instanceName returns the instance identifier used in output file names.
func (cfg *Config) instanceName(configPath string) string {
	if cfg.Log.Name != "" {
		return cfg.Log.Name
	}
	if configPath != "" {
		base := filepath.Base(configPath)
		stem := strings.TrimSuffix(base, filepath.Ext(base))
		if stem != "" {
			return stem
		}
	}
	return "satpulselab"
}

func (hc HTTPConfig) history() time.Duration {
	if hc.History == nil {
		return defaultHTTPHistory
	}
	return time.Duration(*hc.History) * time.Second
}
