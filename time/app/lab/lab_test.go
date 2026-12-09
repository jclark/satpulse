package lab

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jclark/satpulse/gps/gpsprot"
	"github.com/jclark/satpulse/gps/lib/ntptime"
	"github.com/jclark/satpulse/gps/lib/opt"
	"github.com/jclark/satpulse/gps/ptime"
)

func TestHandlePulseEndToEnd(t *testing.T) {
	dir := t.TempDir()
	tempFile := filepath.Join(dir, "tcxo_temp")
	if err := os.WriteFile(tempFile, []byte("28250\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	temps, err := newTempSampler([]TempConfig{{Name: "tcxo", Path: tempFile}})
	if err != nil {
		t.Fatal(err)
	}
	rf, err := openRunFiles(dir, "mctc")
	if err != nil {
		t.Fatal(err)
	}
	defer rf.close()

	meta := &Metadata{
		Version:   "test",
		StartTime: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		Instance:  "mctc",
		Run:       rf.run,
		PHC:       PHCMetadata{Device: "/dev/ptp_mctc", ExttsChans: 21, Temp: "tcxo"},
		Channels: []ChanMetadata{
			{Name: "f9t", PHCIndex: 7, Serial: "/dev/ttyS1"},
			{Name: "rb", PHCIndex: 17},
		},
		Temp: []TempMetadata{{Name: "tcxo", Path: tempFile}},
	}
	if err := rf.writeMeta(meta); err != nil {
		t.Fatal(err)
	}

	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := newStreamHub(10)
	status := newRunStatus(meta, rf.streamPath, rf.metaPath, &ntptime.State{Synchronized: true}, temps, hub)
	qStore := newQErrStore()
	recvs := []*chanReceiver{
		{chanName: "f9t", qErr: qStore},
		nil,
	}

	utc1 := time.Date(2026, 6, 1, 12, 0, 1, 0, time.UTC)
	qStore.add("f9t", &gpsprot.TimeMsg{
		Ref:         gpsprot.PrePulse,
		TAITime:     ptime.Unix(utc1.Unix()+37, 0),
		PulseOffset: opt.Make(-2.5),
	}, lg, status.addWarning)

	tracker := newPulseTracker()
	ch0 := &resolvedChan{cfgIndex: 0, name: "f9t", index: 7}
	ch1 := &resolvedChan{cfgIndex: 1, name: "rb", index: 17}

	// Emit one pulse on f9t (with qErr + PHC temp) and one on rb (PHC temp only).
	now := time.Now().UTC()
	ts0 := ptime.Unix(1000, 100)
	handlePulse(lg, "tcxo", rawPulse{
		ch:        ch0,
		timestamp: ts0,
		tRead:     now,
		pair:      &clockPair{phc: ts0.Add(time.Millisecond), sys: utc1.Add(time.Millisecond), precision: 5 * time.Nanosecond},
	}, tracker, recvs, temps, rf, hub, status, status.addWarning)

	ts1 := ptime.Unix(1000, 500000100)
	handlePulse(lg, "tcxo", rawPulse{
		ch:        ch1,
		timestamp: ts1,
		tRead:     now,
		pair:      &clockPair{phc: ts1.Add(time.Millisecond), sys: utc1.Add(501 * time.Millisecond), precision: 5 * time.Nanosecond},
	}, tracker, recvs, temps, rf, hub, status, status.addWarning)

	// Verify file contents
	data, err := os.ReadFile(rf.streamPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2", len(lines))
	}
	var rec0, rec1 Record
	if err := json.Unmarshal([]byte(lines[0]), &rec0); err != nil {
		t.Fatalf("unmarshal rec0: %v", err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &rec1); err != nil {
		t.Fatalf("unmarshal rec1: %v", err)
	}
	if rec0.Chan != "f9t" || rec0.QErr == nil || *rec0.QErr != -2.5 || rec0.Temp != nil || rec0.RefTemp == nil || *rec0.RefTemp != 28.25 {
		t.Errorf("unexpected rec0: %+v", rec0)
	}
	if rec0.TPulse == nil || !rec0.TPulse.Equal(utc1) {
		t.Errorf("rec0.TPulse = %v, want %v", rec0.TPulse, utc1)
	}
	if rec1.Chan != "rb" || rec1.QErr != nil || rec1.Temp != nil || rec1.RefTemp == nil || *rec1.RefTemp != 28.25 {
		t.Errorf("unexpected rec1: %+v", rec1)
	}

	// Verify status snapshot
	snap := status.snapshot()
	if snap.Channels[0].Pulses != 1 || snap.Channels[0].QErrMatched != 1 || snap.Channels[1].Pulses != 1 {
		t.Errorf("unexpected channel status: %+v", snap.Channels)
	}
	if snap.HistoryLen != 2 {
		t.Errorf("HistoryLen = %d, want 2", snap.HistoryLen)
	}
}
