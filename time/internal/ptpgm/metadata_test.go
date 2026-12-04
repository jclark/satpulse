package ptpgm

import (
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/jclark/satpulse/time/lib/ptp"
	"github.com/jclark/satpulse/time/lib/ptpmsg"
)

const testMetadataLine = `{"clockQuality":{"clockClass":6,"clockAccuracy":33,"offsetScaledLogVariance":20061},"timeTraceable":true,"frequencyTraceable":true,"timeSource":32}`

var testMetadata = ptp.TimingMetadata{
	ClockQuality:       ptpmsg.ClockQuality{ClockClass: 6, ClockAccuracy: 33, OffsetScaledLogVariance: 20061},
	TimeTraceable:      true,
	FrequencyTraceable: true,
	TimeSource:         32,
}

func TestParseTimingMetadata(t *testing.T) {
	tests := []struct {
		name      string
		line      string
		expect    ptp.TimingMetadata
		expectErr bool
	}{
		{name: "valid", line: testMetadataLine, expect: testMetadata},
		{name: "unknown member", line: strings.Replace(testMetadataLine, `"timeSource":32`, `"timeSource":32,"status":{}`, 1), expect: testMetadata},
		{name: "missing member", line: strings.Replace(testMetadataLine, `,"timeSource":32`, "", 1), expectErr: true},
		{name: "missing nested member", line: strings.Replace(testMetadataLine, `"clockClass":6,`, "", 1), expectErr: true},
		{name: "out of range", line: strings.Replace(testMetadataLine, `"clockClass":6`, `"clockClass":256`, 1), expectErr: true},
		{name: "wrong type", line: strings.Replace(testMetadataLine, `"timeTraceable":true`, `"timeTraceable":1`, 1), expectErr: true},
		{name: "name in another case", line: strings.Replace(testMetadataLine, `"timeSource"`, `"TimeSource"`, 1), expectErr: true},
		{name: "null member", line: strings.Replace(testMetadataLine, `"timeSource":32`, `"timeSource":null`, 1), expectErr: true},
		{name: "null", line: "null", expectErr: true},
		{name: "not an object", line: "[]", expectErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseTimingMetadata([]byte(tc.line))
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.expect) {
				t.Errorf("got  %+v\nwant %+v", got, tc.expect)
			}
		})
	}
}

// TestMetadataServer runs one connection after another through the
// server, each a sequence of lines, and checks the events delivered.
func TestMetadataServer(t *testing.T) {
	lost := metadataEvent{}
	got := func(md ptp.TimingMetadata) metadataEvent { return metadataEvent{md: &md} }
	tests := []struct {
		name   string
		lines  []string // each followed by a newline; the GNSS end then closes
		expect []metadataEvent
	}{
		{"two lines", []string{testMetadataLine, testMetadataLine}, []metadataEvent{got(testMetadata), got(testMetadata), lost}},
		{"invalid line", []string{testMetadataLine, "{}", testMetadataLine}, []metadataEvent{got(testMetadata), lost}},
		{"too long", []string{testMetadataLine, strings.Repeat(" ", maxMetadataLine) + testMetadataLine}, []metadataEvent{got(testMetadata), lost}},
		// A connection on which no metadata came was not a source.
		{"no metadata", nil, nil},
		{"invalid first line", []string{"{}"}, nil},
	}
	synctest.Test(t, func(t *testing.T) {
		ln := newFakeListener()
		events := make(chan metadataEvent)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runMetadataServer(ctx, ln, events, slog.New(slog.NewTextHandler(io.Discard, nil)))
		}()
		for _, tc := range tests {
			gnss := ln.connect()
			go func() {
				for _, l := range tc.lines {
					if _, err := gnss.Write([]byte(l + "\n")); err != nil {
						break
					}
				}
				gnss.Close()
			}()
			var evs []metadataEvent
			for range tc.expect {
				evs = append(evs, <-events)
			}
			if !reflect.DeepEqual(evs, tc.expect) {
				t.Errorf("%s: got %+v, want %+v", tc.name, evs, tc.expect)
			}
			// The server frees the connection's slot after delivering its
			// loss.
			synctest.Wait()
			select {
			case ev := <-events:
				t.Errorf("%s: unexpected event %+v", tc.name, ev)
			default:
			}
		}
		// A second connection is refused while one is open.
		first := ln.connect()
		if _, err := first.Write([]byte(testMetadataLine + "\n")); err != nil {
			t.Fatal(err)
		}
		<-events
		second := ln.connect()
		if _, err := second.Read(make([]byte, 1)); err != io.EOF {
			t.Errorf("second connection: read error %v, want EOF", err)
		}
		// Shutdown closes the open connection and the listener.
		cancel()
		<-done
		if _, err := first.Read(make([]byte, 1)); err != io.EOF {
			t.Errorf("open connection after shutdown: read error %v, want EOF", err)
		}
		select {
		case <-ln.closed:
		default:
			t.Error("listener not closed on shutdown")
		}
	})
}

// TestListenMetadata uses real Unix sockets, which cannot run in a synctest
// bubble; nothing in it waits.
func TestListenMetadata(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "md")
	ln, err := ListenMetadata(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ListenMetadata(path); err == nil {
		t.Error("listening while another listener is open: no error")
	}
	// A socket left behind by a listener that has gone is stale.
	ln.SetUnlinkOnClose(false)
	ln.Close()
	ln, err = ListenMetadata(path)
	if err != nil {
		t.Fatalf("stale socket: %v", err)
	}
	ln.Close()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ListenMetadata(file); err == nil {
		t.Error("listening on a regular file: no error")
	}
	if _, err := net.Dial("unix", path); err == nil {
		t.Error("listener still accepting after Close")
	}
}
