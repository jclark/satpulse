package lab

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
)

func TestOpenRunFiles(t *testing.T) {
	dir := t.TempDir()
	rf, err := openRunFiles(dir, "exp", "s1")
	if err != nil {
		t.Fatalf("openRunFiles: %v", err)
	}
	defer rf.close()
	if expect := filepath.Join(dir, "exp.s1.jsonl.gz"); rf.streamPath != expect {
		t.Errorf("got %s, want %s", rf.streamPath, expect)
	}
	// A run never appends to the file of another.
	if rf2, err := openRunFiles(dir, "exp", "s1"); err == nil {
		rf2.close()
		t.Errorf("opened %s a second time", rf.streamPath)
	}
}

func TestRecordJSONFormat(t *testing.T) {
	tRead := time.Date(2026, 6, 1, 12, 0, 0, 500000, time.UTC)
	tPulse := time.Date(2026, 6, 1, 12, 0, 0, 123, time.UTC)
	qErr := -3.456
	rec := Record{
		Chan:      "f9t",
		Timestamp: ptime.SubnanoTime{Nano: ptime.Unix(12345, 678901234)},
		TRead:     tRead,
		TPulse:    &tPulse,
		QErr:      &qErr,
	}
	line, err := marshalRecord(rec)
	if err != nil {
		t.Fatalf("marshalRecord: %v", err)
	}
	if line[len(line)-1] != '\n' {
		t.Error("expected trailing newline")
	}
	var m map[string]any
	if err := json.Unmarshal(line, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, hasType := m["type"]; hasType {
		t.Error("record must not have a 'type' field")
	}
	if m["chan"] != "f9t" {
		t.Errorf("chan = %v, want f9t", m["chan"])
	}
	if m["timestamp"] != "12345.678901234" {
		t.Errorf("timestamp = %v, want 12345.678901234", m["timestamp"])
	}
	if m["qErr"] != -3.456 {
		t.Errorf("qErr = %v, want -3.456", m["qErr"])
	}

	// Minimal record omits optional fields.
	minLine, err := marshalRecord(Record{
		Chan:      "rb",
		Timestamp: ptime.SubnanoTime{Nano: ptime.Unix(100, 0)},
		TRead:     tRead,
	})
	if err != nil {
		t.Fatalf("marshalRecord minimal: %v", err)
	}
	var m2 map[string]any
	if err := json.Unmarshal(minLine, &m2); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"tPulse", "qErr", "temp", "sensor"} {
		if _, present := m2[k]; present {
			t.Errorf("minimal record unexpectedly included %q", k)
		}
	}
}

func TestSensorRecordJSONFormat(t *testing.T) {
	line, err := marshalRecord(SensorRecord{
		Sensor: "tcxo",
		Temp:   32.5,
		TRead:  time.Date(2026, 6, 1, 12, 0, 0, 500000000, time.UTC),
	})
	if err != nil {
		t.Fatalf("marshalRecord: %v", err)
	}
	const expect = `{"sensor":"tcxo","temp":32.5,"tRead":"2026-06-01T12:00:00.5Z"}` + "\n"
	if string(line) != expect {
		t.Errorf("got  %s\nwant %s", line, expect)
	}
}

// readGzipFile returns the decompressed content of a gzip file, which may have several members.
func readGzipFile(t *testing.T, path string) []byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	data, err := io.ReadAll(gr)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func TestWriteBlock(t *testing.T) {
	rf, err := openRunFiles(t.TempDir(), "exp", "s1")
	if err != nil {
		t.Fatalf("openRunFiles: %v", err)
	}
	defer rf.close()
	// An empty record file is a valid gzip file with no members.
	if info, err := os.Stat(rf.streamPath); err != nil || info.Size() != 0 {
		t.Fatalf("new record file: size %v, err %v", info.Size(), err)
	}
	recs := [][]byte{
		bytes.Repeat([]byte("{\"chan\":\"a\",\"timestamp\":\"1.000000000\"}\n"), 100),
		[]byte("{\"sensor\":\"tcxo\",\"temp\":28.25}\n"),
	}
	for _, r := range recs {
		if err := rf.writeBlock(newBlock(r, time.Time{})); err != nil {
			t.Fatalf("writeBlock: %v", err)
		}
	}
	if got, expect := readGzipFile(t, rf.streamPath), bytes.Join(recs, nil); !bytes.Equal(got, expect) {
		t.Errorf("got  %q\nwant %q", got, expect)
	}
	info, err := os.Stat(rf.streamPath)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Size() != rf.streamSize {
		t.Errorf("got streamSize %d, want %d", rf.streamSize, info.Size())
	}
}
