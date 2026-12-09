package lab

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jclark/satpulse/gps/gpsprot"
	"github.com/jclark/satpulse/gps/lib/opt"
	"github.com/jclark/satpulse/gps/ptime"
)

func TestQErrStoreMatchTAIAndUTC(t *testing.T) {
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := newQErrStore()
	var warnings []string
	onWarn := func(s string) { warnings = append(warnings, s) }

	// UTC second 2026-06-01T12:00:00Z -> TAI is +37s
	utcSec := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	taiMsg := &gpsprot.TimeMsg{
		Ref:         gpsprot.PrePulse,
		TAITime:     ptime.Unix(utcSec.Unix()+37, 0),
		PulseOffset: opt.Make(-4.125),
	}
	if !store.add("f9t", taiMsg, lg, onWarn) {
		t.Fatal("expected TAI PrePulse message to be accepted")
	}

	// Match slightly after and slightly before the top of the second
	if q, ok := store.match(utcSec.Add(150 * time.Microsecond)); !ok || q != -4.125 {
		t.Errorf("match(+150us) = %v, %v; want -4.125, true", q, ok)
	}
	if q, ok := store.match(utcSec.Add(-150 * time.Microsecond)); !ok || q != -4.125 {
		t.Errorf("match(-150us) = %v, %v; want -4.125, true", q, ok)
	}
	// Different second does not match
	if _, ok := store.match(utcSec.Add(time.Second)); ok {
		t.Error("unexpected match for next second")
	}

	// UTC-only PrePulse message
	utcSec2 := utcSec.Add(time.Second)
	utcMsg := &gpsprot.TimeMsg{
		Ref:         gpsprot.PrePulse,
		UTCTime:     opt.Make(ptime.UTC(2026, 6, 1, 12, 0, 1, 0)),
		PulseOffset: opt.Make(12.5),
	}
	if !store.add("f9t", utcMsg, lg, onWarn) {
		t.Fatal("expected UTC PrePulse message to be accepted")
	}
	if q, ok := store.match(utcSec2.Add(20 * time.Nanosecond)); !ok || q != 12.5 {
		t.Errorf("match UTC = %v, %v; want 12.5, true", q, ok)
	}

	// PostPulse message is ignored
	postMsg := &gpsprot.TimeMsg{
		Ref:         gpsprot.PostPulse,
		TAITime:     ptime.Unix(utcSec.Unix()+2+37, 0),
		PulseOffset: opt.Make(1.0),
	}
	if store.add("f9t", postMsg, lg, onWarn) {
		t.Error("expected PostPulse message to be ignored")
	}

	// Value > 100 ns is rejected and warns
	badMsg := &gpsprot.TimeMsg{
		Ref:         gpsprot.PrePulse,
		TAITime:     ptime.Unix(utcSec.Unix()+3+37, 0),
		PulseOffset: opt.Make(100.5),
	}
	if store.add("f9t", badMsg, lg, onWarn) {
		t.Error("expected >100ns PulseOffset to be rejected")
	}
	if len(warnings) != 1 {
		t.Errorf("warnings = %d, want 1", len(warnings))
	}
	if _, ok := store.match(utcSec.Add(3 * time.Second)); ok {
		t.Error("rejected message should not match")
	}
}
