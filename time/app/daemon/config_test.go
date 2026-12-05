package daemon

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jclark/satpulse/gps/app/gpsio"
	"github.com/jclark/satpulse/time/lib/ptp"
	"github.com/jclark/satpulse/time/lib/ptpmsg"
	"github.com/jclark/satpulse/time/phc"
)

const configsDir = "../../../configs"

func TestPHCPinOmittedVersusZero(t *testing.T) {
	// Pinless PHCs accept an omitted pin but reject an explicitly selected
	// pin, including zero. Preserve that distinction through loading.
	for _, explicit := range []bool{false, true} {
		name := "omitted"
		config := "[phc]\ninterface = \"eth0\"\n"
		if explicit {
			name = "explicit zero"
			config += "pin = 0\n"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "satpulse.toml")
			if err := os.WriteFile(path, []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, _, err := LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			pin := cfg.PHC.PinDesc().PinIndex
			if !explicit {
				if pin != nil {
					t.Fatalf("omitted pin resolved to %d, want nil", *pin)
				}
			} else if pin == nil || *pin != 0 {
				t.Fatalf("explicit pin 0 must remain a non-nil pointer to zero, got %v", pin)
			}
		})
	}
}

func TestLoadConfig(t *testing.T) {
	cfgFiles, err := os.ReadDir(configsDir)
	if err != nil {
		t.Fatal(err)
	}
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	count := 0
	for _, f := range cfgFiles {
		if strings.ToLower(filepath.Ext(f.Name())) != ".toml" {
			continue
		}
		path := filepath.Join(configsDir, f.Name())
		count++
		cfg, _, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("error loading %s: %v", path, err)
		}
		if err := cfg.Validate(lg); err != nil {
			t.Fatalf("error validating %s: %v", path, err)
		}
	}
	if count == 0 {
		t.Fatalf("no config files found in %s", configsDir)
	} else {
		t.Logf("tested %d config files from %s", count, configsDir)
	}
}

// TestConfigValidate covers the daemon-level config validations
// that bridge top-level users with per-feature references (currently
// Ntrip mountpoint auth.users).  Internal ntrip validation is
// covered in gps/app/ntrip; this test focuses on cross-table checks
// that only the daemon Config can perform.
func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name      string
		toml      string
		expectErr bool
	}{
		{
			name: "no users, no ntrip auth",
			toml: `
[[ntrip.mountpoint]]
name = "BKK"
`,
		},
		{
			name: "valid user + mountpoint auth.users",
			toml: `
[[user]]
name = "rover1"
password = "p1"

[[ntrip.mountpoint]]
name = "BKK"
auth.users = ["rover1"]
`,
		},
		{
			name: "user without name",
			toml: `
[[user]]
password = "p"
`,
			expectErr: true,
		},
		{
			name: "duplicate user names",
			toml: `
[[user]]
name = "rover1"
[[user]]
name = "rover1"
`,
			expectErr: true,
		},
		{
			name: "mountpoint references undefined user",
			toml: `
[[user]]
name = "rover1"

[[ntrip.mountpoint]]
name = "BKK"
auth.users = ["ghost"]
`,
			expectErr: true,
		},
		{
			name: "auth.anyUser does not need any top-level user",
			toml: `
[[ntrip.mountpoint]]
name = "BKK"
auth.anyUser = true
`,
		},
		{
			name: "ptp.server.socketPath",
			toml: `
[ptp]
server.socketPath = "/run/satpulse-ptp/metadata.sock"
`,
		},
		{
			name: "ptp.ptp4l.udsAddress and ptp.server.socketPath",
			toml: `
[ptp]
ptp4l.udsAddress = "/var/run/ptp4l"
server.socketPath = "/run/satpulse-ptp/metadata.sock"
`,
			expectErr: true,
		},
	}
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := readConfig(strings.NewReader(tc.toml))
			if err != nil {
				t.Fatalf("readConfig: %v", err)
			}
			err = cfg.Validate(lg)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestStreamPullConfig(t *testing.T) {
	cfgStr := `[stream.pull]
ntrip.address = "caster.example.com:2101"
ntrip.mountpoint = "RTCM"
ntrip.username = "u"
ntrip.password = "p"
ntrip.nmeaSend = true`
	cfg, err := readConfig(strings.NewReader(cfgStr))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Stream.Pull.Ntrip == nil {
		t.Fatalf("expected stream.pull.ntrip to be set, got %+v", cfg.Stream)
	}
	n := cfg.Stream.Pull.Ntrip
	if n.Address != "caster.example.com:2101" || n.Mountpoint != "RTCM" || n.Username != "u" || n.Password != "p" || !n.NMEASend {
		t.Errorf("ntrip = %+v", n)
	}
}

func TestSerialPPSConfig(t *testing.T) {
	tests := []struct {
		pin       string
		expect    gpsio.SerialPin
		expectErr bool
	}{
		{pin: "cts", expect: gpsio.SerialPinCTS},
		{pin: "CTS", expect: gpsio.SerialPinCTS},
		{pin: "dcd", expect: gpsio.SerialPinDCD},
		{pin: "dsr", expect: gpsio.SerialPinDSR},
		{pin: "ri", expect: gpsio.SerialPinRI},
		{pin: "Ri", expect: gpsio.SerialPinRI},
		{pin: "", expectErr: true},
		{pin: "rts", expectErr: true},
	}
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tc := range tests {
		t.Run(tc.pin, func(t *testing.T) {
			cfg, err := readConfig(strings.NewReader("[serial.pps]\npin = \"" + tc.pin + "\""))
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("readConfig: %v", err)
			}
			if cfg.Serial.PPS == nil || cfg.Serial.PPS.Pin != tc.expect {
				t.Fatalf("serial PPS config = %+v", cfg.Serial.PPS)
			}
			if err := cfg.Validate(lg); err != nil {
				t.Fatalf("Validate: %v", err)
			}
		})
	}
}

func TestSerialPPSConfigRequiresPin(t *testing.T) {
	cfg, err := readConfig(strings.NewReader("[serial.pps]\ninvertPolarity = true"))
	if err != nil {
		t.Fatalf("readConfig: %v", err)
	}
	err = cfg.Validate(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "pps.pin in the [serial] table must be specified") {
		t.Fatalf("Validate error = %v, want missing pps.pin", err)
	}
}

func TestSerialPPSConfigInvertPolarity(t *testing.T) {
	cfg, err := readConfig(strings.NewReader("[serial.pps]\npin = \"cts\"\ninvertPolarity = true"))
	if err != nil {
		t.Fatalf("readConfig: %v", err)
	}
	if cfg.Serial.PPS == nil || !cfg.Serial.PPS.InvertPolarity {
		t.Fatalf("serial PPS config = %+v, want inverted polarity", cfg.Serial.PPS)
	}
}

func TestSerialPPSConfigRejectsPHC(t *testing.T) {
	cfg, err := readConfig(strings.NewReader(`
[serial.pps]
pin = "cts"

[phc]
interface = "eth0"
`))
	if err != nil {
		t.Fatal(err)
	}
	err = cfg.Validate(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "pps.pin in the [serial] table cannot be used with interface or device in the [phc] table") {
		t.Fatalf("Validate error = %v, want serial PPS/PHC conflict", err)
	}
}

func TestPHCInterfaceAndDeviceConflict(t *testing.T) {
	cfg, err := readConfig(strings.NewReader(`
[phc]
interface = "eth0"
device = "/dev/ptp_tic"
`))
	if err != nil {
		t.Fatal(err)
	}
	err = cfg.Validate(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "interface and device in the [phc] table cannot both be specified") {
		t.Fatalf("Validate error = %v, want interface/device conflict", err)
	}
}

func TestSerialPPSKernelMethodPin(t *testing.T) {
	pins := gpsio.KernelPPSPins()
	for _, pin := range []gpsio.SerialPin{gpsio.SerialPinCTS, gpsio.SerialPinDCD, gpsio.SerialPinRI} {
		t.Run(pin.String(), func(t *testing.T) {
			cfg, err := readConfig(strings.NewReader(`
[serial.pps]
pin = "dcd"

[sample.serial.pps]
method = "kernel"
`))
			if err != nil {
				t.Fatal(err)
			}
			cfg.Serial.PPS.Pin = pin
			err = cfg.Validate(slog.New(slog.NewTextHandler(io.Discard, nil)))
			if expectErr := !slices.Contains(pins, pin); (err != nil) != expectErr {
				t.Fatalf("Validate error = %v, want error %v", err, expectErr)
			}
		})
	}
}

func TestSerialPPSSampleConfig(t *testing.T) {
	cfg := defaultConfig()
	if got := cfg.Sample.Serial.PPS.Method; got != 0 {
		t.Errorf("default method = %v, want automatic selection", got)
	}
	if got := cfg.Sample.Serial.PPS.DelayUncertainty; got != 0.005 {
		t.Errorf("default delayUncertainty = %v, want 0.005", got)
	}
	if got := cfg.Sample.Serial.PPS.MaxDelay; got != 0.8 {
		t.Errorf("default maxDelay = %v, want 0.8", got)
	}
	if got := cfg.Sample.Serial.PPS.MaxWakeupLatency; got != nil {
		t.Errorf("default maxWakeupLatency = %v, want nil", got)
	}

	cfg, err := readConfig(strings.NewReader(`
[sample.serial.pps]
method = "kernel"
delayUncertainty = 0.01
maxDelay = 0.7
maxWakeupLatency = 10e-6
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Sample.Serial.PPS.DelayUncertainty; got != 0.01 {
		t.Errorf("configured delayUncertainty = %v, want 0.01", got)
	}
	if got := cfg.Sample.Serial.PPS.MaxDelay; got != 0.7 {
		t.Errorf("configured maxDelay = %v, want 0.7", got)
	}
	if got := cfg.Sample.Serial.PPS.Method; got != gpsio.PPSMethodKernel {
		t.Errorf("configured method = %v, want %v", got, gpsio.PPSMethodKernel)
	}
	if got := cfg.Sample.Serial.PPS.MaxWakeupLatency; got == nil || *got != 10e-6 {
		t.Errorf("configured maxWakeupLatency = %v, want 10e-6", got)
	}
	if err := cfg.Validate(slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	cfg, err = readConfig(strings.NewReader(`
[sample.serial.pps]
maxWakeupLatency = 0
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Sample.Serial.PPS.MaxWakeupLatency; got == nil || *got != 0 {
		t.Errorf("explicit zero maxWakeupLatency = %v, want pointer to zero", got)
	}
}

func TestSerialPPSSampleConfigRejectsInvalidMethod(t *testing.T) {
	_, err := readConfig(strings.NewReader(`
[sample.serial.pps]
method = "sideband"
`))
	if err == nil {
		t.Fatal("readConfig succeeded with invalid PPS method")
	}
}

func TestSerialPPSSampleConfigRejectsWideInterval(t *testing.T) {
	cfg, err := readConfig(strings.NewReader(`
[sample.serial.pps]
delayUncertainty = 0.2
maxDelay = 0.8
`))
	if err != nil {
		t.Fatal(err)
	}
	err = cfg.Validate(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "delayUncertainty + maxDelay") {
		t.Fatalf("Validate error = %v, want interval-width error", err)
	}
}

func TestPTPConfig(t *testing.T) {
	cfgStr := `[ptp]
	ptp4l.udsAddress = "/tmp/ptp4l"
	domainNumber = 1
	clockAccuracy = 20
	majorSdoId = 2
	minorSdoId = 12
	offsetScaledLogVariance = 0x8000`
	r := strings.NewReader(cfgStr)
	cfg, err := readConfig(r)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PTP.PTP4L.UDSAddress != "/tmp/ptp4l" || cfg.PTP.DomainNumber != 1 || cfg.PTP.MajorSdoID != 2 || cfg.PTP.MinorSdoID != 12 || cfg.PTP.ClockAccuracy != 20 {
		t.Fatal("PTP config not parsed correctly")
	}
	if cfg.PTP.OffsetScaledLogVariance != 0x8000 {
		t.Fatalf("OffsetScaledLogVariance = %d, expect %d", cfg.PTP.OffsetScaledLogVariance, 0x8000)
	}
}

func TestNTPShmConfig(t *testing.T) {
	cfgStr := `[ntp]
shm.segment = 0
shm.precision = -23`
	cfg, err := readConfig(strings.NewReader(cfgStr))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NTP.SHM == nil || cfg.NTP.SHM.Segment == nil || *cfg.NTP.SHM.Segment != 0 {
		t.Fatalf("NTP SHM segment = %+v, want explicit 0", cfg.NTP.SHM)
	}
	if cfg.NTP.SHM.Precision == nil || *cfg.NTP.SHM.Precision != -23 {
		t.Fatalf("NTP SHM precision = %+v, want -23", cfg.NTP.SHM.Precision)
	}
}

func TestConfigSHMFixedPrecision(t *testing.T) {
	cfg := defaultConfig()
	cfg.PHC.Interface = "eth0"
	if got := cfg.shmFixedPrecision(); got != nil {
		t.Fatalf("PHC-mode default SHM fixed precision = %v, want nil", *got)
	}
	cfg.PHC.Interface = ""
	cfg.PHC.Device = "/dev/ptp_tic"
	if got := cfg.shmFixedPrecision(); got != nil {
		t.Fatalf("PHC device default SHM fixed precision = %v, want nil", *got)
	}
	cfg.PHC.Device = ""
	got := cfg.shmFixedPrecision()
	if got == nil || *got != serialSHMPrecision {
		t.Fatalf("serial-mode SHM fixed precision = %v, want %d", got, serialSHMPrecision)
	}
	cfg.Serial.PPS = &SerialPPSConfig{Pin: gpsio.SerialPinCTS}
	got = cfg.shmFixedPrecision()
	if got == nil || *got != serialPPSSHMPrecision {
		t.Fatalf("serial-PPS SHM fixed precision = %v, want %d", got, serialPPSSHMPrecision)
	}
	cfg.Serial.PPS = nil
	cfg, err := readConfig(strings.NewReader(`[ntp]
shm.segment = 2
shm.precision = -23`))
	if err != nil {
		t.Fatal(err)
	}
	got = cfg.shmFixedPrecision()
	if got == nil || *got != -23 {
		t.Fatalf("configured serial-mode SHM fixed precision = %v, want -23", got)
	}
	cfg.PHC.Interface = "eth0"
	got = cfg.shmFixedPrecision()
	if got == nil || *got != -23 {
		t.Fatalf("configured PHC-mode SHM fixed precision = %v, want -23", got)
	}
	cfg.NTP.SHM.Precision = nil
	got = cfg.shmFixedPrecision()
	if got != nil {
		t.Fatalf("default PHC precision = %v, want nil", *got)
	}
}

func TestPTPConfigClockQuality(t *testing.T) {
	tests := []struct {
		name      string
		modify    func(*PTPConfig)
		expect    ptpmsg.ClockQuality
		expectErr bool
	}{
		{
			name:   "defaults",
			modify: func(cfg *PTPConfig) {},
			expect: ptpmsg.ClockQuality{
				ClockClass:              ptpmsg.ClockClassSyncPrimaryRef,
				ClockAccuracy:           ptpmsg.ClockAccuracyWithin250ns,
				OffsetScaledLogVariance: ptpmsg.OffsetScaledLogVarianceUnknown,
			},
		},
		{
			name:   "100ns accuracy",
			modify: func(cfg *PTPConfig) { cfg.ClockAccuracy = 100 },
			expect: ptpmsg.ClockQuality{
				ClockClass:              ptpmsg.ClockClassSyncPrimaryRef,
				ClockAccuracy:           ptpmsg.ClockAccuracyWithin100ns,
				OffsetScaledLogVariance: ptpmsg.OffsetScaledLogVarianceUnknown,
			},
		},
		{
			name:      "zero accuracy",
			modify:    func(cfg *PTPConfig) { cfg.ClockAccuracy = 0 },
			expectErr: true,
		},
		{
			name:      "negative accuracy",
			modify:    func(cfg *PTPConfig) { cfg.ClockAccuracy = -1 },
			expectErr: true,
		},
		{
			name:      "too large accuracy",
			modify:    func(cfg *PTPConfig) { cfg.ClockAccuracy = 20_000_000_000 },
			expectErr: true,
		},
		{
			name:   "explicit offsetScaledLogVariance",
			modify: func(cfg *PTPConfig) { cfg.OffsetScaledLogVariance = 0x8000 },
			expect: ptpmsg.ClockQuality{
				ClockClass:              ptpmsg.ClockClassSyncPrimaryRef,
				ClockAccuracy:           ptpmsg.ClockAccuracyWithin250ns,
				OffsetScaledLogVariance: 0x8000,
			},
		},
		{
			name:   "allanDeviation",
			modify: func(cfg *PTPConfig) { cfg.AllanDeviation = 1e-9 },
			expect: ptpmsg.ClockQuality{
				ClockClass:              ptpmsg.ClockClassSyncPrimaryRef,
				ClockAccuracy:           ptpmsg.ClockAccuracyWithin250ns,
				OffsetScaledLogVariance: ptpmsg.AdevToOffsetScaledLogVariance(1e-9, 1.0),
			},
		},
		{
			name: "both offsetScaledLogVariance and allanDeviation",
			modify: func(cfg *PTPConfig) {
				cfg.OffsetScaledLogVariance = 0x8000
				cfg.AllanDeviation = 1e-9
			},
			expectErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := defaultConfig().PTP
			tt.modify(&cfg)
			got, err := cfg.ClockQuality()
			if (err != nil) != tt.expectErr {
				t.Fatalf("ClockQuality() error = %v, expectErr %v", err, tt.expectErr)
			}
			if !tt.expectErr && got != tt.expect {
				t.Errorf("ClockQuality() = %+v, expect %+v", got, tt.expect)
			}
		})
	}
}

func TestPTPServerConfigValidate(t *testing.T) {
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	tests := []struct {
		name      string
		toml      string
		expectErr bool
	}{
		{name: "ptp4l", toml: "[ptp]\nptp4l.udsAddress = \"/var/run/ptp4l\"\n"},
		{name: "server", toml: "[ptp]\npriority1 = 64\n[ptp.server]\nsocketPath = \"/run/satpulse-ptp/metadata.sock\"\nptpMinorVersion = 0\ntxTimestampTimeout = 0.05\n"},
		{name: "neither", toml: "[ptp]\ndomainNumber = 1\n"},
		{name: "priority1 with ptp4l", toml: "[ptp]\nptp4l.udsAddress = \"/var/run/ptp4l\"\npriority1 = 64\n", expectErr: true},
		{name: "txTimestampTimeout not shorter than sync interval", toml: "[ptp.server]\nsocketPath = \"/run/satpulse-ptp/metadata.sock\"\nlogSyncInterval = -2\ntxTimestampTimeout = 0.25\n", expectErr: true},
		{name: "txTimestampTimeout too large for a Duration", toml: "[ptp.server]\nsocketPath = \"/run/satpulse-ptp/metadata.sock\"\ntxTimestampTimeout = 1e300\n", expectErr: true},
		{name: "server values checked without socketPath", toml: "[ptp.server]\nptpMinorVersion = 2\n", expectErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := readConfig(strings.NewReader(tc.toml))
			if err != nil {
				t.Fatalf("readConfig failed: %v", err)
			}
			err = cfg.Validate(lg)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestPTPServerSettings(t *testing.T) {
	const full = `
[serial]
speed = 9600
[phc]
interface = "eth0"
pin = 0
[log]
verbose = true
[ptp]
domainNumber = 24
priority1 = 64
priority2 = 100
clockIdentity = "001122.fffe.334455"
[ptp.server]
socketPath = "/run/satpulse-ptp/metadata.sock"
logSyncInterval = -1
logAnnounceInterval = 0
logMinDelayReqInterval = -1
ingressLatency = 420
egressLatency = 180
`
	fullSettings := func(minor uint8, minorReason string, txTimeout time.Duration, txReason string) *ptpServerSettings {
		return &ptpServerSettings{
			Instance: ptp.Config{
				ClockIdentity:          ptpmsg.ClockIdentity{0x00, 0x11, 0x22, 0xff, 0xfe, 0x33, 0x44, 0x55},
				DomainNumber:           24,
				Priority1:              64,
				Priority2:              100,
				PTPMinorVersion:        minor,
				LogSyncInterval:        -1,
				LogAnnounceInterval:    0,
				LogMinDelayReqInterval: -1,
				IngressLatency:         420,
				EgressLatency:          180,
				AnnounceReceiptTimeout: 3,
			},
			TxTimestampTimeout:       txTimeout,
			PTPMinorVersionReason:    minorReason,
			TxTimestampTimeoutReason: txReason,
		}
	}
	const minimal = "[phc]\ninterface = \"eth0\"\n[ptp.server]\nsocketPath = \"/run/satpulse-ptp/metadata.sock\"\n"
	minimalSettings := &ptpServerSettings{
		Instance: ptp.Config{
			ClockIdentity:          ptpmsg.ClockIdentity{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 'S', 'P'},
			Priority1:              128,
			Priority2:              128,
			PTPMinorVersion:        1,
			LogAnnounceInterval:    1,
			AnnounceReceiptTimeout: 3,
		},
		TxTimestampTimeout:       10 * time.Millisecond,
		PTPMinorVersionReason:    "default",
		TxTimestampTimeoutReason: "default",
	}
	withID := func(s *ptpServerSettings, minor uint8, minorReason string, id ptpmsg.ClockIdentity) *ptpServerSettings {
		c := *s
		c.Instance.PTPMinorVersion, c.PTPMinorVersionReason, c.Instance.ClockIdentity = minor, minorReason, id
		return &c
	}
	id2008 := ptpmsg.ClockIdentity{0xaa, 0xbb, 0xcc, 0xff, 0xfe, 0xdd, 0xee, 0xff}
	sdoSettings := *minimalSettings
	sdoSettings.Instance.DomainNumber, sdoSettings.Instance.MajorSdoID, sdoSettings.Instance.MinorSdoID = 130, 3, 2
	const sdo = "[ptp]\ndomainNumber = 130\nmajorSdoId = 3\nminorSdoId = 2\n"
	const cm4Flags = phc.DriverNoPTPv21 | phc.DriverSlowTxTS
	mac := []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	tests := []struct {
		name      string
		toml      string
		flags     phc.DriverFlags
		expect    *ptpServerSettings
		expectErr bool
	}{
		{
			name:   "CM4/CM5 defaults",
			toml:   full,
			flags:  cm4Flags,
			expect: fullSettings(0, "hardware does not timestamp PTPv2.1", 100*time.Millisecond, "hardware has slow TX timestamps"),
		},
		{
			name:   "generic defaults",
			toml:   full,
			expect: fullSettings(1, "default", 10*time.Millisecond, "default"),
		},
		{
			name:   "configured over hardware defaults",
			toml:   full + "ptpMinorVersion = 1\ntxTimestampTimeout = 0.2\n",
			flags:  cm4Flags,
			expect: fullSettings(1, "configured", 200*time.Millisecond, "configured"),
		},
		{name: "minimal", toml: minimal, expect: minimalSettings},
		{
			name:   "zero clockIdentity derives from MAC",
			toml:   "[phc]\ninterface = \"eth0\"\n[ptp]\nclockIdentity = \"000000.0000.000000\"\nserver.socketPath = \"/run/satpulse-ptp/metadata.sock\"\n",
			expect: minimalSettings,
		},
		{name: "clockIdentityVersion 0", toml: minimal + "clockIdentityVersion = 0\n", expect: withID(minimalSettings, 1, "default", id2008)},
		{
			name:   "PTPv2.0 derives a 1588-2008 clockIdentity",
			toml:   minimal + "ptpMinorVersion = 0\n",
			expect: withID(minimalSettings, 0, "configured", id2008),
		},
		{
			name:   "clockIdentityVersion 1 with PTPv2.0",
			toml:   minimal + "ptpMinorVersion = 0\nclockIdentityVersion = 1\n",
			expect: withID(minimalSettings, 0, "configured", minimalSettings.Instance.ClockIdentity),
		},
		{name: "initialListen", toml: minimal + "initialListen = true\nannounceReceiptTimeout = 5\n", expect: func() *ptpServerSettings {
			c := *minimalSettings
			c.Instance.InitialListen, c.Instance.AnnounceReceiptTimeout = true, 5
			return &c
		}()},
		{name: "announceReceiptTimeout 1", toml: minimal + "announceReceiptTimeout = 1\n", expectErr: true},
		{name: "clockIdentityVersion 2", toml: minimal + "clockIdentityVersion = 2\n", expectErr: true},
		{name: "missing interface", toml: "[ptp.server]\nsocketPath = \"/run/satpulse-ptp/metadata.sock\"\n", expectErr: true},
		{name: "missing socketPath", toml: "[phc]\ninterface = \"eth0\"\n", expectErr: true},
		{name: "ptp4l and server", toml: minimal + "[ptp]\nptp4l.udsAddress = \"/var/run/ptp4l\"\n", expectErr: true},
		{name: "ptpMinorVersion 2", toml: minimal + "ptpMinorVersion = 2\n", expectErr: true},
		{name: "majorSdoId 16", toml: minimal + "[ptp]\nmajorSdoId = 16\n", expectErr: true},
		{name: "sdoId 0x302", toml: minimal + sdo, expect: &sdoSettings},
		{name: "sdoId 0x302 in PTPv2.0", toml: minimal + "ptpMinorVersion = 0\n" + sdo, expectErr: true},
		{name: "sdoId 0x302 on CM4/CM5", toml: minimal + sdo, flags: cm4Flags, expectErr: true},
		{name: "sdoId 0 with domainNumber 128", toml: minimal + "[ptp]\ndomainNumber = 128\n", expectErr: true},
		{name: "sdoId 0x100 with domainNumber 240", toml: minimal + "[ptp]\ndomainNumber = 240\nmajorSdoId = 1\n", expectErr: true},
		{name: "sdoId 0x102", toml: minimal + "[ptp]\ndomainNumber = 130\nmajorSdoId = 1\nminorSdoId = 2\n", expectErr: true},
		{name: "sdoId 0x200", toml: minimal + "[ptp]\ndomainNumber = 130\nmajorSdoId = 2\n", expectErr: true},
		{name: "all-ones clockIdentity", toml: minimal + "[ptp]\nclockIdentity = \"ffffff.ffff.ffffff\"\n", expectErr: true},
		{name: "txTimestampTimeout not below sync interval", toml: minimal + "logSyncInterval = -2\ntxTimestampTimeout = 0.25\n", expectErr: true},
		{name: "CM4/CM5 default timeout not below sync interval", toml: minimal + "logSyncInterval = -4\n", flags: cm4Flags, expectErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := readConfig(strings.NewReader(tc.toml))
			if err != nil {
				t.Fatalf("readConfig failed: %v", err)
			}
			var res *ptpServerSettings
			err = cfg.Validate(lg)
			if err == nil {
				err = cfg.validatePTPServer()
			}
			if err == nil {
				res, err = cfg.ptpServerSettings(tc.flags, mac)
			}
			if tc.expectErr {
				var ce *configError
				if !errors.As(err, &ce) {
					t.Fatalf("got error %v, want a configError", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(res, tc.expect) {
				t.Errorf("got  %+v\nwant %+v", res, tc.expect)
			}
		})
	}
}
