package lab

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jclark/satpulse/gps/lib/ntptime"
)

func TestHTTPEndpoints(t *testing.T) {
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	meta := &Metadata{
		Version:   "test",
		StartTime: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		Instance:  "mctc",
		Run:       1,
		PHC:       PHCMetadata{Device: "/dev/ptp_mctc", ExttsChans: 21},
		Channels:  []ChanMetadata{{Name: "f9t", PHCIndex: 7}},
	}
	metaJSON, _ := json.MarshalIndent(meta, "", "  ")
	store := newRecordStore(blockSize, time.Hour)
	status := newRunStatus(meta, "/tmp/mctc.1.jsonl.gz", "/tmp/mctc.1.meta.json", &ntptime.State{Synchronized: true}, nil, store)
	status.addWarning("test warning")

	store.add([]byte("{\"chan\":\"f9t\",\"timestamp\":\"1.000000000\"}\n"), time.Now())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(newHTTPMux(ctx, lg, meta, metaJSON, status, store))
	defer srv.Close()

	// GET /meta
	resp, err := http.Get(srv.URL + "/meta")
	if err != nil {
		t.Fatalf("GET /meta: %v", err)
	}
	var gotMeta Metadata
	if err := json.NewDecoder(resp.Body).Decode(&gotMeta); err != nil {
		t.Fatalf("decode /meta: %v", err)
	}
	resp.Body.Close()
	if gotMeta.Instance != "mctc" || len(gotMeta.Channels) != 1 {
		t.Errorf("unexpected /meta: %+v", gotMeta)
	}

	// GET /status
	resp, err = http.Get(srv.URL + "/status")
	if err != nil {
		t.Fatalf("GET /status: %v", err)
	}
	var gotStatus StatusSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&gotStatus); err != nil {
		t.Fatalf("decode /status: %v", err)
	}
	resp.Body.Close()
	if !gotStatus.NTP.Synchronized || len(gotStatus.Warnings) != 1 {
		t.Errorf("unexpected /status: %+v", gotStatus)
	}

	// GET / (HTML status page)
	resp, err = http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "satpulselab: mctc") || !strings.Contains(string(body), "test warning") {
		t.Errorf("status page missing expected content")
	}

	// GET /stream (backfill + live)
	streamCtx, streamCancel := context.WithCancel(context.Background())
	defer streamCancel()
	req, _ := http.NewRequestWithContext(streamCtx, "GET", srv.URL+"/stream", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /stream: %v", err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	if !sc.Scan() {
		t.Fatalf("expected history line from /stream: %v", sc.Err())
	}
	if !strings.Contains(sc.Text(), `"timestamp":"1.000000000"`) {
		t.Errorf("history line = %q", sc.Text())
	}
	store.add([]byte("{\"chan\":\"f9t\",\"timestamp\":\"2.000000000\"}\n"), time.Now())
	if !sc.Scan() {
		t.Fatalf("expected live line from /stream: %v", sc.Err())
	}
	if !strings.Contains(sc.Text(), `"timestamp":"2.000000000"`) {
		t.Errorf("live line = %q", sc.Text())
	}
	streamCancel()
}

func newTestServer(t *testing.T, meta *Metadata) (*httptest.Server, *recordStore) {
	t.Helper()
	metaJSON, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	store := newRecordStore(blockSize, time.Hour)
	status := newRunStatus(meta, "/tmp/mctc.7.jsonl.gz", "/tmp/mctc.7.meta.json", &ntptime.State{Synchronized: true}, nil, store)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(newHTTPMux(ctx, lg, meta, metaJSON, status, store))
	t.Cleanup(srv.Close)
	return srv, store
}

func httpGetBody(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	return string(body)
}

func TestStatusPageEntryPoint(t *testing.T) {
	meta := &Metadata{
		Version:   "test",
		StartTime: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		Instance:  "mctc",
		Run:       7,
		PHC:       PHCMetadata{Device: "/dev/ptp_mctc", ExttsChans: 21},
		Channels:  []ChanMetadata{{Name: `</script><!-- "a" & 'b'`, PHCIndex: 7}},
	}
	srv, _ := newTestServer(t, meta)
	page := httpGetBody(t, srv.URL+"/")
	const link = `<link rel="describes" type="application/x-ndjson" href="stream?run=7">`
	if !strings.Contains(page, link) {
		t.Errorf("status page does not contain %s", link)
	}
	const open = `<script type="application/json" id="phase-meta">`
	_, rest, ok := strings.Cut(page, open)
	if !ok {
		t.Fatalf("status page does not contain %s", open)
	}
	// The first </script> ends the element, as it does for an HTML parser.
	block, _, ok := strings.Cut(rest, "</script>")
	if !ok {
		t.Fatalf("metadata block is not terminated")
	}
	if strings.Contains(block, "<!--") {
		t.Errorf("metadata block contains <!--")
	}
	var got, expect Metadata
	if err := json.Unmarshal([]byte(block), &got); err != nil {
		t.Fatalf("unmarshal metadata block: %v\n%s", err, block)
	}
	if err := json.Unmarshal([]byte(httpGetBody(t, srv.URL+"/meta")), &expect); err != nil {
		t.Fatalf("unmarshal /meta: %v", err)
	}
	if !reflect.DeepEqual(got, expect) {
		t.Errorf("got  %+v\nwant %+v", got, expect)
	}
	if !reflect.DeepEqual(&got, meta) {
		t.Errorf("got  %+v\nwant %+v", &got, meta)
	}
}

func TestStreamRun(t *testing.T) {
	const line = `{"chan":"f9t","timestamp":"1.000000000"}`
	tests := []struct {
		name         string
		query        string
		expectStatus int
		expectLine   string
	}{
		{name: "no run", query: "", expectStatus: http.StatusOK, expectLine: line},
		{name: "current run", query: "?run=7", expectStatus: http.StatusOK, expectLine: line},
		{name: "current run with history", query: "?run=7&history=1", expectStatus: http.StatusOK, expectLine: line},
		{name: "other run", query: "?run=6", expectStatus: http.StatusNotFound},
		{name: "unparsable run", query: "?run=x", expectStatus: http.StatusBadRequest},
		{name: "current run with invalid history", query: "?run=7&history=x", expectStatus: http.StatusBadRequest},
	}
	srv, store := newTestServer(t, &Metadata{Instance: "mctc", Run: 7})
	store.add([]byte(line+"\n"), time.Now())
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, "GET", srv.URL+"/stream"+tc.query, nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.expectStatus {
				t.Fatalf("got status %d, want %d", resp.StatusCode, tc.expectStatus)
			}
			if tc.expectStatus != http.StatusOK {
				if ct := resp.Header.Get("Content-Type"); strings.Contains(ct, "ndjson") {
					t.Errorf("error response has Content-Type %s", ct)
				}
				return
			}
			sc := bufio.NewScanner(resp.Body)
			if !sc.Scan() {
				t.Fatalf("no line from stream: %v", sc.Err())
			}
			if sc.Text() != tc.expectLine {
				t.Errorf("got  %s\nwant %s", sc.Text(), tc.expectLine)
			}
		})
	}
}

func TestStreamEncoding(t *testing.T) {
	tests := []struct {
		name           string
		acceptEncoding string
		expectEncoding string
	}{
		{name: "gzip", acceptEncoding: "gzip", expectEncoding: "gzip"},
		{name: "gzip among others", acceptEncoding: "br;q=1.0, gzip;q=0.8", expectEncoding: "gzip"},
		{name: "identity", acceptEncoding: "identity"},
		{name: "gzip refused", acceptEncoding: "gzip;q=0"},
	}
	line := func(i int) []byte {
		return fmt.Appendf(nil, "{\"chan\":\"f9t\",\"timestamp\":\"%d.000000000\"}\n", i)
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Blocks of a few lines, so that the history has several blocks and a partly filled one.
			store := newRecordStore(100, time.Hour)
			meta := &Metadata{Instance: "mctc", Run: 7}
			status := newRunStatus(meta, "", "", nil, nil, store)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			lg := slog.New(slog.NewTextHandler(io.Discard, nil))
			srv := httptest.NewServer(newHTTPMux(ctx, lg, meta, nil, status, store))
			defer srv.Close()
			var history, live []byte
			for i := range 10 {
				history = append(history, line(i)...)
				store.add(line(i), time.Now())
			}
			if _, blocks, _ := store.stats(); blocks < 2 {
				t.Fatalf("history has %d blocks, want several", blocks)
			}
			req, err := http.NewRequest("GET", srv.URL+"/stream", nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			// Setting the header stops the client from decompressing the response itself.
			req.Header.Set("Accept-Encoding", tc.acceptEncoding)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			defer resp.Body.Close()
			if got := resp.Header.Get("Content-Encoding"); got != tc.expectEncoding {
				t.Fatalf("got Content-Encoding %q, want %q", got, tc.expectEncoding)
			}
			body := io.Reader(resp.Body)
			if tc.expectEncoding == "gzip" {
				gr, err := gzip.NewReader(resp.Body)
				if err != nil {
					t.Fatalf("gzip.NewReader: %v", err)
				}
				// The response is a single gzip stream, not a series of members.
				gr.Multistream(false)
				body = gr
			}
			for i := 10; i < 13; i++ {
				live = append(live, line(i)...)
				store.add(line(i), time.Now())
			}
			expect := append(history, live...)
			got := make([]byte, len(expect))
			if _, err := io.ReadFull(body, got); err != nil {
				t.Fatalf("read stream: %v", err)
			}
			if !bytes.Equal(got, expect) {
				t.Errorf("got  %q\nwant %q", got, expect)
			}
			// When the server stops, the stream ends cleanly, with a valid checksum for a gzip stream.
			cancel()
			rest, err := io.ReadAll(body)
			if err != nil || len(rest) != 0 {
				t.Errorf("end of stream: got %q, err %v", rest, err)
			}
		})
	}
}
