package lab

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jclark/satpulse/gps/app/cmd"
	"github.com/jclark/satpulse/gps/gpsprot"
	"github.com/jclark/satpulse/gps/gpsreg"
)

func TestGPSConfigCasicVendor(t *testing.T) {
	tomlCfg := `
[phc]
device = "/dev/ptp_mctc"

[[channel]]
name = "atgm"
phc.index = 2
serial.device = "/dev/ttyS2"
serial.speed = 9600
gps.config = true
gps.vendor = "casic"
gps.minElevation = 10
`
	cfg, err := readConfig(strings.NewReader(tomlCfg))
	if err != nil {
		t.Fatalf("readConfig: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	g := &cfg.Channel[0].GPS
	if !g.Config {
		t.Fatal("expected gps.config = true")
	}
	if g.Vendor != gpsreg.VendorZhongke {
		t.Fatalf("gps.vendor = %v, want %v", g.Vendor, gpsreg.VendorZhongke)
	}
	vendors, err := cmd.ResolveVendors(g.Vendor)
	if err != nil {
		t.Fatalf("ResolveVendors: %v", err)
	}
	if !slices.Equal(vendors, []gpsreg.Vendor{gpsreg.VendorZhongke}) {
		t.Fatalf("vendors = %v, want [Zhongke]", vendors)
	}
	// CASIC is marked experimental in gpsreg; specifying gps.vendor = "casic"
	// must include its ConfigProtocol and CASICBin packet format.
	if protos := gpsreg.CreateConfigProtocols(vendors); len(protos) != 1 {
		t.Fatalf("CreateConfigProtocols(casic) len = %d, want 1", len(protos))
	}
	formats := gpsreg.CreatePacketFormats(vendors)
	hasCasic := false
	for _, f := range formats {
		if f.Tag() == gpsreg.TagCASICBin {
			hasCasic = true
			break
		}
	}
	if !hasCasic {
		t.Error("CreatePacketFormats(casic) missing CASICBin format")
	}
	tgt, err := g.target()
	if err != nil {
		t.Fatalf("target: %v", err)
	}
	if want := gpsprot.PVTMsgTimePulse | gpsprot.PVTMsgTAI; tgt.Opts.PVTMsg != want {
		t.Errorf("PVTMsg = %v, want %v", tgt.Opts.PVTMsg, want)
	}
	if !tgt.Opts.NMEAMsg.IsSet() || tgt.Opts.NMEAMsg.Get() != gpsprot.NMEAMsgNone {
		t.Errorf("NMEAMsg = %v, want NMEAMsgNone", tgt.Opts.NMEAMsg)
	}
	if tp, ok := tgt.Props.GetTimePulse(); !ok || tp.Period != time.Second || tp.Width != defaultPPSWidth {
		t.Errorf("TimePulse = %+v (ok=%v), want 1s PPS", tp, ok)
	}
	if el, ok := tgt.Props.GetMinElevation(); !ok || el != 10*gpsprot.Degrees {
		t.Errorf("MinElevation = %v (ok=%v), want 10 deg", el, ok)
	}
}

func TestGPSConfigDisabledIsNoOp(t *testing.T) {
	g := GPSConfig{Config: false, Vendor: gpsreg.VendorZhongke}
	tgt, err := g.target()
	if err != nil {
		t.Fatalf("target: %v", err)
	}
	if !tgt.NoOp() {
		t.Error("expected NoOp target when gps.config is false")
	}
}
