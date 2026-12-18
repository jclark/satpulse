package lab

import (
	"encoding/json"
	"io"
	"log/slog"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jclark/satpulse/gps/gpsprot"
	"github.com/jclark/satpulse/gps/lib/ntptime"
	"github.com/jclark/satpulse/gps/lib/opt"
	"github.com/jclark/satpulse/gps/ptime"
)

func TestNewSession(t *testing.T) {
	// The first 48 bits are the time in milliseconds: 2026-06-01T12:00:00Z is 0x19e830e1a00 ms.
	start := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	re := regexp.MustCompile(`^019e830e-1a00-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	s := newSession(start)
	if !re.MatchString(s) {
		t.Errorf("got %s, want a version 7 UUID that matches %s", s, re)
	}
	if s == newSession(start) {
		t.Errorf("two sessions are both %s", s)
	}
	// Sessions sort by when they started.
	if later := newSession(start.Add(time.Millisecond)); later <= s {
		t.Errorf("got %s for a later session, which does not sort after %s", later, s)
	}
}

func TestHandlePulseEndToEnd(t *testing.T) {
	dir := t.TempDir()
	rf, err := openRunFiles(dir, "mctc", "s1")
	if err != nil {
		t.Fatal(err)
	}
	defer rf.close()

	meta := &Metadata{
		Session:  "s1",
		Version:  "test",
		Instance: "mctc",
		PHC:      PHCMetadata{Device: "/dev/ptp_mctc", ExttsChans: 21, Sensor: "tcxo"},
		Channels: []ChanMetadata{
			{Name: "f9t", PHCIndex: 7, Subnano: true, Serial: "/dev/ttyS1"},
			{Name: "rb", PHCIndex: 17},
		},
		Sensors: []SensorMetadata{{Name: "tcxo", Path: "/sys/bus/iio/devices/iio:device0", Device: "tmp117", Measure: []string{"temp"}}},
	}
	metaLine, err := marshalRecord(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := rf.writeBlock(newBlock(metaLine, time.Time{})); err != nil {
		t.Fatal(err)
	}

	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := newRecordStore(blockSize, time.Hour)
	status := newRunStatus(meta, rf.streamPath, time.Now(), &ntptime.State{Synchronized: true}, nil, store)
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

	// Emit one pulse on f9t (with qErr), one on rb, and one sensor reading.
	now := time.Now().UTC()
	ts0 := ptime.Unix(1000, 100)
	handlePulse(lg, rawPulse{
		ch:        ch0,
		timestamp: ptime.SubnanoTime{Nano: ts0, NanoFrac: -0.3751},
		tRead:     now,
		pair:      &clockPair{phc: ts0.Add(time.Millisecond), sys: utc1.Add(time.Millisecond), precision: 5 * time.Nanosecond},
	}, tracker, recvs, rf, store, status, status.addWarning)

	ts1 := ptime.Unix(1000, 500000100)
	handlePulse(lg, rawPulse{
		ch:        ch1,
		timestamp: ptime.SubnanoTime{Nano: ts1},
		tRead:     now,
		pair:      &clockPair{phc: ts1.Add(time.Millisecond), sys: utc1.Add(501 * time.Millisecond), precision: 5 * time.Nanosecond},
	}, tracker, recvs, rf, store, status, status.addWarning)

	writeRecord(lg, SensorRecord{Sensor: "tcxo", Temp: 28.25, TRead: utc1.Add(250 * time.Millisecond)}, rf, store)
	writeBlock(lg, store.finish(time.Now()), rf)

	// Verify file contents
	data := readGzipFile(t, rf.streamPath)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 4 {
		t.Fatalf("got %d lines, want 4", len(lines))
	}
	// The file starts with the metadata record, which is the one that has a session.
	if !strings.HasPrefix(lines[0], `{"session":"`) {
		t.Errorf("first line is not a metadata record: %s", lines[0])
	}
	var gotMeta Metadata
	if err := json.Unmarshal([]byte(lines[0]), &gotMeta); err != nil {
		t.Fatalf("unmarshal metadata: %v", err)
	}
	if !reflect.DeepEqual(&gotMeta, meta) {
		t.Errorf("got  %+v\nwant %+v", &gotMeta, meta)
	}
	lines = lines[1:]
	if expect := `{"sensor":"tcxo","temp":28.25,"tRead":"2026-06-01T12:00:01.25Z"}`; lines[2] != expect {
		t.Errorf("got  %s\nwant %s", lines[2], expect)
	}
	var rec0, rec1 Record
	if err := json.Unmarshal([]byte(lines[0]), &rec0); err != nil {
		t.Fatalf("unmarshal rec0: %v", err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &rec1); err != nil {
		t.Fatalf("unmarshal rec1: %v", err)
	}
	if rec0.Timestamp != (ptime.SubnanoTime{Nano: ts0, NanoFrac: -0.375}) || rec1.Timestamp != (ptime.SubnanoTime{Nano: ts1}) {
		t.Errorf("unexpected exported timestamps: %s, %s", rec0.Timestamp, rec1.Timestamp)
	}
	if rec0.Chan != "f9t" || rec0.QErr == nil || *rec0.QErr != -2.5 {
		t.Errorf("unexpected rec0: %+v", rec0)
	}
	if rec0.TPulse == nil || !rec0.TPulse.Equal(utc1) {
		t.Errorf("rec0.TPulse = %v, want %v", rec0.TPulse, utc1)
	}
	if rec1.Chan != "rb" || rec1.QErr != nil {
		t.Errorf("unexpected rec1: %+v", rec1)
	}

	// Verify status snapshot
	snap := status.snapshot()
	if ts := snap.Channels[0].LastTimestamp; ts == nil || ts.Nano != ts0 || ts.NanoFrac != -0.3751 {
		t.Errorf("lost internal timestamp precision: %#v", ts)
	}
	if snap.Channels[0].Pulses != 1 || snap.Channels[0].QErrMatched != 1 || snap.Channels[1].Pulses != 1 {
		t.Errorf("unexpected channel status: %+v", snap.Channels)
	}
	if snap.HistoryBlocks != 1 {
		t.Errorf("HistoryBlocks = %d, want 1", snap.HistoryBlocks)
	}
}
