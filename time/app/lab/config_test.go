package lab

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jclark/satpulse/gps/gpsprot"
)

const configsDir = "../../../configs/satpulselab"

func TestLoadConfig(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(configsDir, "*.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatalf("no config files found in %s", configsDir)
	}
	for _, path := range paths {
		cfg, _, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("error loading %s: %v", path, err)
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("error validating %s: %v", path, err)
		}
	}
}

func TestConfigValid(t *testing.T) {
	tomlCfg := `
[phc]
device = "/dev/ptp_mctc"
sensor = "tcxo"

[[channel]]
name = "f9t"
phc.index = 7
serial.device = "/dev/ttyS1"
serial.speed = 115200
gps.config = true
gps.vendor = "u-blox"
gps.fixedPosLLH = [13.75, 100.5, 10.0]
gps.antennaCableDelay = 25.0
gps.timeGNSS = "GPS"

[[channel]]
name = "f9t_proxy"
phc.index = 0
tcp.address = "127.0.0.1:2005"

[[channel]]
name = "rb"
phc.index = 17
oscillator = true
sensor = "rb_temp"

[[sensor]]
name = "tcxo"
path = "/sys/bus/iio/devices/iio:device0"

[[sensor]]
name = "rb_temp"
path = "/sys/class/hwmon/hwmon0/temp1_input"

[http]
listen = ":8080"
history = 1000

[log]
dir = "/tmp/lab"
name = "exp1"
`
	cfg, err := readConfig(strings.NewReader(tomlCfg))
	if err != nil {
		t.Fatalf("readConfig: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if cfg.Channel[0].Oscillator || !cfg.Channel[2].Oscillator {
		t.Errorf("Oscillator = %v, %v, want false, true", cfg.Channel[0].Oscillator, cfg.Channel[2].Oscillator)
	}
	if got := cfg.instanceName("/etc/satpulselab.d/other.toml"); got != "exp1" {
		t.Errorf("instanceName = %q, want exp1", got)
	}
	if got := cfg.HTTP.history(); got != 1000*time.Second {
		t.Errorf("history = %v, want 1000s", got)
	}

	tgt, err := cfg.Channel[0].GPS.target()
	if err != nil {
		t.Fatalf("GPS.target: %v", err)
	}
	if want := gpsprot.PVTMsgTimePulse | gpsprot.PVTMsgTAI; tgt.Opts.PVTMsg != want {
		t.Errorf("PVTMsg = %v, want %v", tgt.Opts.PVTMsg, want)
	}
	if !tgt.Opts.NMEAMsg.IsSet() || tgt.Opts.NMEAMsg.Get() != gpsprot.NMEAMsgNone {
		t.Errorf("NMEAMsg = %v, want NMEAMsgNone", tgt.Opts.NMEAMsg)
	}
	tp, ok := tgt.Props.GetTimePulse()
	if !ok || tp.Period != time.Second || tp.Width != defaultPPSWidth {
		t.Errorf("TimePulse = %+v (ok=%v), want 1s PPS", tp, ok)
	}
	if delay, ok := tgt.Props.GetAntennaCableDelay(); !ok || delay != 25*time.Nanosecond {
		t.Errorf("AntennaCableDelay = %v (ok=%v), want 25ns", delay, ok)
	}
	if gnss, ok := tgt.Props.GetTimeGNSS(); !ok || gnss != gpsprot.GPS {
		t.Errorf("TimeGNSS = %v (ok=%v), want GPS", gnss, ok)
	}
	mode, ok := tgt.Props.GetMode()
	if !ok || !mode.Static || mode.PosType != gpsprot.PosTypeLLH {
		t.Errorf("Mode = %+v (ok=%v), want static LLH", mode, ok)
	}
}

func TestConfigInstanceNameDefault(t *testing.T) {
	cfg := defaultConfig()
	if got := cfg.instanceName("/etc/satpulselab.d/mctc-tcxo.toml"); got != "mctc-tcxo" {
		t.Errorf("instanceName = %q, want mctc-tcxo", got)
	}
	if got := cfg.instanceName(""); got != "satpulselab" {
		t.Errorf("instanceName empty = %q, want satpulselab", got)
	}
}

func TestConfigErrors(t *testing.T) {
	tests := []struct {
		name string
		toml string
	}{
		{
			name: "missing phc",
			toml: "[[channel]]\nname = 'a'\nphc.index = 0\n",
		},
		{
			name: "both device and interface",
			toml: "[phc]\ndevice = '/dev/ptp0'\ninterface = 'eth0'\n[[channel]]\nname = 'a'\nphc.index = 0\n",
		},
		{
			name: "no channels",
			toml: "[phc]\ndevice = '/dev/ptp0'\n",
		},
		{
			name: "duplicate channel names",
			toml: "[phc]\ndevice = '/dev/ptp0'\n[[channel]]\nname = 'a'\nphc.index = 0\n[[channel]]\nname = 'a'\nphc.index = 1\n",
		},
		{
			name: "missing phc index and pin",
			toml: "[phc]\ndevice = '/dev/ptp0'\n[[channel]]\nname = 'a'\n",
		},
		{
			name: "both serial and tcp",
			toml: "[phc]\ndevice = '/dev/ptp0'\n[[channel]]\nname = 'a'\nphc.index = 0\nserial.device = '/dev/ttyS0'\ntcp.address = '127.0.0.1:2000'\n",
		},
		{
			name: "gps config on tcp",
			toml: "[phc]\ndevice = '/dev/ptp0'\n[[channel]]\nname = 'a'\nphc.index = 0\ntcp.address = '127.0.0.1:2000'\ngps.config = true\n",
		},
		{
			name: "gps config without receiver",
			toml: "[phc]\ndevice = '/dev/ptp0'\n[[channel]]\nname = 'a'\nphc.index = 0\ngps.config = true\n",
		},
		{
			name: "unknown phc sensor",
			toml: "[phc]\ndevice = '/dev/ptp0'\nsensor = 'missing'\n[[channel]]\nname = 'a'\nphc.index = 0\n",
		},
		{
			name: "unknown channel sensor",
			toml: "[phc]\ndevice = '/dev/ptp0'\n[[channel]]\nname = 'a'\nphc.index = 0\nsensor = 'missing'\n",
		},
		{
			name: "duplicate serial device",
			toml: "[phc]\ndevice = '/dev/ptp0'\n[[channel]]\nname = 'a'\nphc.index = 0\nserial.device = '/dev/ttyS0'\n[[channel]]\nname = 'b'\nphc.index = 1\nserial.device = '/dev/ttyS0'\n",
		},
		{
			name: "negative http history",
			toml: "[phc]\ndevice = '/dev/ptp0'\n[[channel]]\nname = 'a'\nphc.index = 0\n[http]\nhistory = -1\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := readConfig(strings.NewReader(tc.toml))
			if err != nil {
				t.Fatalf("unexpected decode error: %v", err)
			}
			if err := cfg.Validate(); err == nil {
				t.Errorf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}

func TestConfigUnknownFieldRejected(t *testing.T) {
	_, err := readConfig(strings.NewReader("[phc]\ndevice = '/dev/ptp0'\nbogus = 1\n"))
	if err == nil {
		t.Error("expected error for unknown TOML field")
	}
}

func TestSubnanoPolicy(t *testing.T) {
	for _, tc := range []struct {
		setting       string
		name          string
		request, warn bool
	}{
		{"", "jclark MCTC", true, false},
		{"", "other", false, false},
		{"", "", false, false},
		{"subnano = false", "jclark MCTC", false, false},
		{"subnano = true", "other", true, true},
		{"subnano = true", "jclark MCTC", true, true},
	} {
		cfg, err := readConfig(strings.NewReader("[phc]\ndevice = \"/dev/ptp0\"\n" + tc.setting + "\n"))
		if err != nil {
			t.Fatal(err)
		}
		request, warn := subnanoPolicy(cfg.PHC.Subnano, tc.name)
		if request != tc.request || warn != tc.warn {
			t.Errorf("%q, %q: request %t, warn %t", tc.setting, tc.name, request, warn)
		}
	}
}
