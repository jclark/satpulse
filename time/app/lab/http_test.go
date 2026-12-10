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

// testMetaBlock returns the metadata record for meta, as a line and as a block.
func testMetaBlock(t *testing.T, meta *Metadata) ([]byte, *block) {
	t.Helper()
	line, err := marshalRecord(meta)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	return line, newBlock(line, time.Time{})
}

func newTestServer(t *testing.T, meta *Metadata) (*httptest.Server, *recordStore) {
	t.Helper()
	metaJSON, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	_, metaBlock := testMetaBlock(t, meta)
	store := newRecordStore(blockSize, time.Hour)
	status := newRunStatus(meta, "/tmp/mctc.7.jsonl.gz", time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC), &ntptime.State{Synchronized: true}, nil, store)
	status.addWarning("test warning")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(newHTTPMux(ctx, lg, meta, metaJSON, metaBlock, status, store))
	t.Cleanup(srv.Close)
	return srv, store
}

func TestStatusPage(t *testing.T) {
	// A channel name that would end the script element if it were not escaped.
	srv, _ := newTestServer(t, &Metadata{Session: "s1", Instance: "mctc", Channels: []ChanMetadata{{Name: `</script><!-- "a" & 'b'`, PHCIndex: 7}}})
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /: %v", err)
	}
	page := string(body)
	// The link is how a program that is given the address of the page finds the stream.
	for _, expect := range []string{
		`<link rel="describes" type="application/x-ndjson" href="stream">`,
		"satpulselab: mctc",
		"test warning",
		"&#34;session&#34;: &#34;s1&#34;",
	} {
		if !strings.Contains(page, expect) {
			t.Errorf("status page does not contain %s", expect)
		}
	}
	// The status is embedded for programs, which get the path of the record file from it.
	const open = `<script type="application/json" id="satpulselab-status">`
	_, rest, ok := strings.Cut(page, open)
	if !ok {
		t.Fatalf("status page does not contain %s", open)
	}
	// The first </script> ends the element, as it does for an HTML parser.
	block, _, ok := strings.Cut(rest, "</script>")
	if !ok {
		t.Fatalf("status block is not terminated")
	}
	if strings.Contains(block, "<!--") {
		t.Errorf("status block contains <!--")
	}
	var got StatusSnapshot
	if err := json.Unmarshal([]byte(block), &got); err != nil {
		t.Fatalf("unmarshal status block: %v\n%s", err, block)
	}
	got.UptimeSeconds = 0
	expect := StatusSnapshot{
		Instance:   "mctc",
		StartTime:  time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		StreamPath: "/tmp/mctc.7.jsonl.gz",
		NTP:        got.NTP,
		PHC:        got.PHC,
		Channels:   got.Channels,
		Warnings:   got.Warnings,
	}
	if !reflect.DeepEqual(got, expect) {
		t.Errorf("got  %+v\nwant %+v", got, expect)
	}
	if len(got.Channels) != 1 || got.Channels[0].Name != `</script><!-- "a" & 'b'` || len(got.Warnings) != 1 {
		t.Errorf("got channels %+v, warnings %+v", got.Channels, got.Warnings)
	}
}

func TestStream(t *testing.T) {
	meta := &Metadata{Session: "s1", Instance: "mctc", Channels: []ChanMetadata{{Name: "f9t", PHCIndex: 7}}}
	metaLine, _ := testMetaBlock(t, meta)
	const history = `{"chan":"f9t","timestamp":"1.000000000"}`
	const live = `{"chan":"f9t","timestamp":"2.000000000"}`
	// Every connection gets the metadata record first, whatever history it asks for.
	tests := []struct {
		name         string
		query        string
		expectStatus int
		expect       []string
	}{
		{name: "all history", query: "", expectStatus: http.StatusOK, expect: []string{strings.TrimSuffix(string(metaLine), "\n"), history, live}},
		{name: "some history", query: "?history=60", expectStatus: http.StatusOK, expect: []string{strings.TrimSuffix(string(metaLine), "\n"), history, live}},
		{name: "no history", query: "?history=0", expectStatus: http.StatusOK, expect: []string{strings.TrimSuffix(string(metaLine), "\n"), live}},
		{name: "invalid history", query: "?history=x", expectStatus: http.StatusBadRequest},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, store := newTestServer(t, meta)
			store.add([]byte(history+"\n"), time.Now())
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
			// The response headers have arrived, so the client is subscribed.
			store.add([]byte(live+"\n"), time.Now())
			sc := bufio.NewScanner(resp.Body)
			var got []string
			for len(got) < len(tc.expect) && sc.Scan() {
				got = append(got, sc.Text())
			}
			if !reflect.DeepEqual(got, tc.expect) {
				t.Errorf("got  %q\nwant %q (err %v)", got, tc.expect, sc.Err())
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
			meta := &Metadata{Session: "s1", Instance: "mctc"}
			metaLine, metaBlock := testMetaBlock(t, meta)
			status := newRunStatus(meta, "", time.Time{}, nil, nil, store)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			lg := slog.New(slog.NewTextHandler(io.Discard, nil))
			srv := httptest.NewServer(newHTTPMux(ctx, lg, meta, nil, metaBlock, status, store))
			defer srv.Close()
			// The stream starts with the metadata record, as the record file does.
			history := bytes.Clone(metaLine)
			var live []byte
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
