package lab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
	"github.com/jclark/satpulse/time/internal/proxy"
	"github.com/jclark/satpulse/time/lib/circbuf"
)

const (
	httpShutdownTimeout = time.Second
	streamWriteTimeout  = 10 * time.Second
	streamClientBuf     = 2048
)

// streamHub holds an in-memory ring buffer of recent JSONL lines and fans out
// live lines to connected HTTP /stream clients without blocking the publisher.
type streamHub struct {
	mu      sync.Mutex
	closed  bool
	ring    *circbuf.Buffer[[]byte]
	clients map[chan []byte]struct{}
}

func newStreamHub(historyCap int) *streamHub {
	h := &streamHub{
		clients: make(map[chan []byte]struct{}),
	}
	if historyCap > 0 {
		h.ring = circbuf.New[[]byte](historyCap)
	}
	return h
}

func (h *streamHub) publish(line []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	if h.ring != nil {
		h.ring.Append(line)
	}
	for ch := range h.clients {
		select {
		case ch <- line:
		default:
			// Slow client fell behind; disconnect it so publishing never blocks.
			delete(h.clients, ch)
			close(ch)
		}
	}
}

// subscribe atomically snapshots up to maxHistory buffered lines (negative means all)
// and registers a live channel that receives every subsequent line with no gaps or duplicates.
func (h *streamHub) subscribe(maxHistory int) (history [][]byte, ch <-chan []byte, unsub func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ring != nil && h.ring.Len() > 0 && maxHistory != 0 {
		n := h.ring.Len()
		if maxHistory > 0 && maxHistory < n {
			n = maxHistory
		}
		history = make([][]byte, n)
		for i := range n {
			history[i] = h.ring.Last(n - 1 - i)
		}
	}
	c := make(chan []byte, streamClientBuf)
	if h.closed {
		close(c)
		return history, c, func() {}
	}
	h.clients[c] = struct{}{}
	return history, c, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if _, ok := h.clients[c]; ok {
			delete(h.clients, c)
			close(c)
		}
	}
}

func (h *streamHub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for ch := range h.clients {
		delete(h.clients, ch)
		close(ch)
	}
}

func (h *streamHub) stats() (clients, histLen, histCap int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ring != nil {
		histLen = h.ring.Len()
		histCap = h.ring.Cap()
	}
	return len(h.clients), histLen, histCap
}

func startHTTP(ctx context.Context, lg *slog.Logger, wg *sync.WaitGroup, cfg HTTPConfig, meta *Metadata, status *runStatus, hub *streamHub) (net.Addr, error) {
	if cfg.Listen == "" {
		return nil, nil
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		return nil, err
	}
	metaJSON, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		ln.Close()
		return nil, err
	}
	metaJSON = append(metaJSON, '\n')

	mux := newHTTPMux(ctx, lg, meta, metaJSON, status, hub)
	srv := &http.Server{Handler: mux}
	wg.Go(func() {
		lg.Info("HTTP server listening", "addr", ln.Addr().String())
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			lg.Error("HTTP serve error", "err", err)
		}
		lg.Debug("HTTP server stopped", "addr", ln.Addr().String())
	})
	wg.Go(func() {
		<-ctx.Done()
		hub.close()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			lg.Error("HTTP server shutdown error", "err", err)
		}
	})
	return ln.Addr(), nil
}

func newHTTPMux(ctx context.Context, lg *slog.Logger, meta *Metadata, metaJSON []byte, status *runStatus, hub *streamHub) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		handleStatusPage(w, meta, metaJSON, status)
	})
	mux.HandleFunc("GET /meta", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(metaJSON)
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		data, err := json.MarshalIndent(status.snapshot(), "", "  ")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		data = append(data, '\n')
		w.Write(data)
	})
	mux.HandleFunc("GET /stream", func(w http.ResponseWriter, r *http.Request) {
		handleStream(ctx, lg, w, r, meta.Run, hub)
	})
	return mux
}

// handleStream serves the record stream. A run parameter, as in the link of
// the status page, makes a client that read the metadata of one run get 404
// rather than the records of a later run.
func handleStream(ctx context.Context, lg *slog.Logger, w http.ResponseWriter, r *http.Request, run int, hub *streamHub) {
	query := r.URL.Query()
	if q := query.Get("run"); q != "" {
		n, err := strconv.Atoi(q)
		if err != nil {
			http.Error(w, "invalid run parameter", http.StatusBadRequest)
			return
		}
		if n != run {
			http.Error(w, "not the current run", http.StatusNotFound)
			return
		}
	}
	maxHist := -1
	if q := query.Get("history"); q != "" {
		n, err := strconv.Atoi(q)
		if err != nil || n < 0 {
			http.Error(w, "invalid history parameter", http.StatusBadRequest)
			return
		}
		maxHist = n
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	rc := http.NewResponseController(w)
	history, ch, unsub := hub.subscribe(maxHist)
	defer unsub()

	if !writeLines(lg, w, rc, history...) {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.Context().Done():
			return
		case line, ok := <-ch:
			if !ok {
				return
			}
			if !writeLines(lg, w, rc, line) {
				return
			}
		}
	}
}

func writeLines(lg *slog.Logger, w http.ResponseWriter, rc *http.ResponseController, lines ...[]byte) bool {
	err := rc.SetWriteDeadline(time.Now().Add(streamWriteTimeout))
	for _, line := range lines {
		if err != nil {
			break
		}
		_, err = w.Write(line)
	}
	if err == nil {
		err = rc.Flush()
	}
	if err == nil {
		return true
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		lg.Info("HTTP stream client is not keeping up, disconnecting")
	} else if !proxy.IsNormalConnClose(err) {
		lg.Debug("error writing HTTP stream response", "err", err)
	}
	return false
}

type statusPageData struct {
	Meta     *Metadata
	Status   StatusSnapshot
	MetaJSON string
	// MetaBlock is the metadata JSON as the content of a script element. It relies
	// on encoding/json writing <, > and & as \u escapes, so it cannot end the element.
	MetaBlock template.JS
	Uptime    string
}

func handleStatusPage(w http.ResponseWriter, meta *Metadata, metaJSON []byte, status *runStatus) {
	snap := status.snapshot()
	data := statusPageData{
		Meta:      meta,
		Status:    snap,
		MetaJSON:  string(metaJSON),
		MetaBlock: template.JS(metaJSON),
		Uptime:    (time.Duration(snap.UptimeSeconds) * time.Second).String(),
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := statusPageTmpl.Execute(w, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

var statusPageTmpl = template.Must(template.New("status").Funcs(template.FuncMap{
	"fmtFloat": func(f *float64, prec int) string {
		if f == nil {
			return "-"
		}
		return fmt.Sprintf("%.*f", prec, *f)
	},
	"fmtTime": func(t *time.Time) string {
		if t == nil {
			return "-"
		}
		return t.Format(time.RFC3339Nano)
	},
	"fmtPTime": func(t *ptime.Time) string {
		if t == nil {
			return "-"
		}
		return t.String()
	},
	"fmtPin": func(p *uint32) string {
		if p == nil {
			return "-"
		}
		return strconv.FormatUint(uint64(*p), 10)
	},
	"fmtDurNs": func(ns int64) string {
		if ns == 0 {
			return "-"
		}
		return (time.Duration(ns) * time.Nanosecond).String()
	},
}).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>satpulselab: {{.Status.Instance}} #{{.Status.Run}}</title>
<link rel="describes" type="application/x-ndjson" href="stream?run={{.Status.Run}}">
<style>
body { font-family: system-ui, sans-serif; max-width: 72rem; margin: 1.5rem auto; padding: 0 1rem; color: #1a1a1a; }
h1, h2 { margin-top: 1.5rem; }
table { border-collapse: collapse; width: 100%; margin: 0.75rem 0; font-size: 0.92rem; }
th, td { border: 1px solid #d0d7de; padding: 0.35rem 0.6rem; text-align: left; }
th { background: #f6f8fa; }
code, pre { font-family: ui-monospace, monospace; font-size: 0.88rem; }
pre { background: #f6f8fa; border: 1px solid #d0d7de; padding: 0.75rem; overflow-x: auto; }
.ok { color: #1a7f37; font-weight: 600; }
.warn { color: #9a6700; font-weight: 600; }
.bad { color: #cf222e; font-weight: 600; }
nav a { margin-right: 1rem; }
</style>
</head>
<body>
<h1>satpulselab: {{.Status.Instance}} (run {{.Status.Run}})</h1>
<nav>
<a href="/stream">JSONL Stream (/stream)</a>
<a href="/meta">Metadata JSON (/meta)</a>
<a href="/status">Status JSON (/status)</a>
</nav>

<h2>Run</h2>
<table>
<tr><th>Version</th><td>{{.Meta.Version}}</td></tr>
<tr><th>Started</th><td>{{.Status.StartTime.Format "2006-01-02T15:04:05Z07:00"}} (uptime {{.Uptime}})</td></tr>
<tr><th>Stream file</th><td><code>{{.Status.StreamPath}}</code></td></tr>
<tr><th>Metadata file</th><td><code>{{.Status.MetaPath}}</code></td></tr>
<tr><th>HTTP stream clients</th><td>{{.Status.StreamClients}} (in-memory history: {{.Status.HistoryLen}} / {{.Status.HistoryCap}})</td></tr>
</table>

<h2>System clock &amp; PHC</h2>
<table>
<tr><th>System clock NTP</th><td>{{if .Status.NTP.Synchronized}}<span class="ok">synchronized</span>{{else}}<span class="bad">unsynchronized</span>{{end}} (est {{fmtDurNs .Status.NTP.EstErrorNs}}, max {{fmtDurNs .Status.NTP.MaxErrorNs}})</td></tr>
<tr><th>PHC</th><td><code>{{.Status.PHC.Device}}</code>{{if .Status.PHC.Interface}} ({{.Status.PHC.Interface}}{{if .Meta.PHC.Driver}}, {{.Meta.PHC.Driver}}{{end}}){{end}}</td></tr>
<tr><th>PHC frequency offset</th><td>{{printf "%.3f" .Status.PHC.FreqOffsetPPB}} ppb (changes: {{.Status.PHC.FreqChanges}})</td></tr>
<tr><th>PHC steps detected</th><td>{{if gt .Status.PHC.StepCount 0}}<span class="bad">{{.Status.PHC.StepCount}}</span>{{else}}0{{end}}</td></tr>
<tr><th>Cross-timestamp precision</th><td>{{fmtDurNs .Status.PHC.PrecisionNs}}{{if .Status.PHC.RelFreqPPM}} (rel freq {{fmtFloat .Status.PHC.RelFreqPPM 3}} ppm){{end}}</td></tr>
</table>

<h2>Channels</h2>
<table>
<tr>
<th>Name</th><th>Index</th><th>Pin</th><th>Edges</th><th>Pulses</th><th>Last timestamp</th><th>Last tPulse</th><th>Last qErr (ns)</th><th>qErr matched/missed</th><th>Receiver</th><th>Sensor</th>
</tr>
{{range .Status.Channels}}
<tr>
<td><strong>{{.Name}}</strong></td>
<td>{{.PHCIndex}}</td>
<td>{{fmtPin .PHCPin}}</td>
<td>{{if .Edges}}{{.Edges}}{{else}}-{{end}}</td>
<td>{{.Pulses}}</td>
<td><code>{{fmtPTime .LastTimestamp}}</code></td>
<td><code>{{fmtTime .LastTPulse}}</code></td>
<td>{{fmtFloat .LastQErr 3}}</td>
<td>{{if .ReceiverKind}}{{.QErrMatched}} / {{.QErrMissed}}{{else}}-{{end}}</td>
<td>{{if .ReceiverKind}}{{.ReceiverKind}}: <code>{{.ReceiverSource}}</code>{{if not .ReceiverConnected}} <span class="bad">(disconnected{{if .ReceiverError}}: {{.ReceiverError}}{{end}})</span>{{end}}{{else}}-{{end}}</td>
<td>{{if .Sensor}}{{.Sensor}}{{else}}-{{end}}</td>
</tr>
{{end}}
</table>

{{if .Status.Sensors}}
<h2>Sensors</h2>
<table>
<tr><th>Name</th><th>Device</th><th>Path</th><th>Celsius</th><th>Updated</th><th>Status</th></tr>
{{range .Status.Sensors}}
<tr>
<td><strong>{{.Name}}</strong></td>
<td>{{if .Device}}{{.Device}}{{else}}-{{end}}</td>
<td><code>{{.Path}}</code></td>
<td>{{fmtFloat .Celsius 4}}</td>
<td><code>{{fmtTime .UpdatedAt}}</code></td>
<td>{{if .Error}}<span class="bad">{{.Error}}</span>{{else if .Stale}}<span class="warn">stale</span>{{else}}<span class="ok">ok</span>{{end}}</td>
</tr>
{{end}}
</table>
{{end}}

{{if .Status.Warnings}}
<h2>Warnings ({{len .Status.Warnings}})</h2>
<table>
<tr><th>Time</th><th>Message</th></tr>
{{range .Status.Warnings}}
<tr><td><code>{{.Time.Format "2006-01-02T15:04:05Z07:00"}}</code></td><td class="warn">{{.Message}}</td></tr>
{{end}}
</table>
{{end}}

<h2>Metadata</h2>
<pre>{{.MetaJSON}}</pre>
<script type="application/json" id="phase-meta">{{.MetaBlock}}</script>
</body>
</html>
`))
