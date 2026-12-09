package lab

import (
	"bufio"
	"context"
	"encoding/json"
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

func TestStreamHubHistoryAndLive(t *testing.T) {
	hub := newStreamHub(3)
	hub.publish([]byte("{\"n\":1}\n"))
	hub.publish([]byte("{\"n\":2}\n"))
	hub.publish([]byte("{\"n\":3}\n"))
	hub.publish([]byte("{\"n\":4}\n")) // overwrites n=1

	hist, ch, unsub := hub.subscribe(-1)
	defer unsub()
	if len(hist) != 3 {
		t.Fatalf("hist len = %d, want 3", len(hist))
	}
	want := []string{"{\"n\":2}\n", "{\"n\":3}\n", "{\"n\":4}\n"}
	for i, w := range want {
		if string(hist[i]) != w {
			t.Errorf("hist[%d] = %q, want %q", i, hist[i], w)
		}
	}

	hub.publish([]byte("{\"n\":5}\n"))
	got := <-ch
	if string(got) != "{\"n\":5}\n" {
		t.Errorf("live = %q, want n=5", got)
	}

	// Limited history request
	hist1, _, unsub1 := hub.subscribe(1)
	defer unsub1()
	if len(hist1) != 1 || string(hist1[0]) != "{\"n\":5}\n" {
		t.Errorf("hist1 = %q, want [n=5]", hist1)
	}
	// Zero history request
	hist0, _, unsub0 := hub.subscribe(0)
	defer unsub0()
	if len(hist0) != 0 {
		t.Errorf("hist0 len = %d, want 0", len(hist0))
	}
}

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
	hub := newStreamHub(10)
	status := newRunStatus(meta, "/tmp/mctc.1.jsonl", "/tmp/mctc.1.meta.json", &ntptime.State{Synchronized: true}, nil, hub)
	status.addWarning("test warning")

	hub.publish([]byte("{\"chan\":\"f9t\",\"timestamp\":\"1.000000000\"}\n"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(newHTTPMux(ctx, lg, meta, metaJSON, status, hub))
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
	hub.publish([]byte("{\"chan\":\"f9t\",\"timestamp\":\"2.000000000\"}\n"))
	if !sc.Scan() {
		t.Fatalf("expected live line from /stream: %v", sc.Err())
	}
	if !strings.Contains(sc.Text(), `"timestamp":"2.000000000"`) {
		t.Errorf("live line = %q", sc.Text())
	}
	streamCancel()
}

func newTestServer(t *testing.T, meta *Metadata) (*httptest.Server, *streamHub) {
	t.Helper()
	metaJSON, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	hub := newStreamHub(10)
	status := newRunStatus(meta, "/tmp/mctc.7.jsonl", "/tmp/mctc.7.meta.json", &ntptime.State{Synchronized: true}, nil, hub)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(newHTTPMux(ctx, lg, meta, metaJSON, status, hub))
	t.Cleanup(srv.Close)
	return srv, hub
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
	srv, hub := newTestServer(t, &Metadata{Instance: "mctc", Run: 7})
	hub.publish([]byte(line + "\n"))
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
