package lab

import (
	"compress/flate"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
	"github.com/jclark/satpulse/time/internal/proxy"
)

const (
	httpShutdownTimeout = time.Second
	streamWriteTimeout  = 10 * time.Second
)

func startHTTP(ctx context.Context, lg *slog.Logger, wg *sync.WaitGroup, cfg HTTPConfig, meta *Metadata, status *runStatus, store *recordStore) (net.Addr, error) {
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

	mux := newHTTPMux(ctx, lg, meta, metaJSON, status, store)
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
		store.close()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			lg.Error("HTTP server shutdown error", "err", err)
		}
	})
	return ln.Addr(), nil
}

func newHTTPMux(ctx context.Context, lg *slog.Logger, meta *Metadata, metaJSON []byte, status *runStatus, store *recordStore) *http.ServeMux {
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
		handleStream(ctx, lg, w, r, meta.Run, store)
	})
	return mux
}

// handleStream serves the record stream. A run parameter, as in the link of
// the status page, makes a client that read the metadata of one run get 404
// rather than the records of a later run. A history parameter limits the
// history that precedes the live records to that many seconds.
func handleStream(ctx context.Context, lg *slog.Logger, w http.ResponseWriter, r *http.Request, run int, store *recordStore) {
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
	maxAge := time.Duration(-1)
	if q := query.Get("history"); q != "" {
		n, err := strconv.Atoi(q)
		if err != nil || n < 0 {
			http.Error(w, "invalid history parameter", http.StatusBadRequest)
			return
		}
		maxAge = time.Duration(n) * time.Second
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Vary", "Accept-Encoding")
	sw := &streamWriter{w: w, rc: http.NewResponseController(w)}
	if acceptsGzip(r) {
		w.Header().Set("Content-Encoding", "gzip")
		sw.gzip = true
	}
	blocks, open, ch, unsub := store.subscribe(maxAge, time.Now())
	defer unsub()
	err := sw.writeHistory(blocks, open)
	for err == nil {
		select {
		case <-r.Context().Done():
			return
		case <-ctx.Done():
			if err = sw.finish(); err == nil {
				return
			}
		case line, ok := <-ch:
			if !ok {
				if err = sw.finish(); err == nil {
					return
				}
			} else {
				err = sw.writeLine(line)
			}
		}
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		lg.Info("HTTP stream client is not keeping up, disconnecting")
	} else if !proxy.IsNormalConnClose(err) {
		lg.Debug("error writing HTTP stream response", "err", err)
	}
}

// acceptsGzip reports whether the client accepts a gzip-compressed response.
func acceptsGzip(r *http.Request) bool {
	for _, enc := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		name, params, _ := strings.Cut(enc, ";")
		if strings.TrimSpace(name) == "gzip" && strings.ReplaceAll(params, " ", "") != "q=0" {
			return true
		}
	}
	return false
}

// streamWriter writes the record stream to an HTTP client, either as plain
// lines or as a single gzip stream. In a gzip stream the history blocks are
// sent as they were compressed, and the lines that follow them are compressed
// for this client.
type streamWriter struct {
	w    http.ResponseWriter
	rc   *http.ResponseController
	gzip bool
	// fw compresses the lines that follow the history blocks. Nothing may be
	// written to w directly once it has been created.
	fw   *flate.Writer
	crc  uint32 // CRC-32 of the records sent so far
	size uint32 // size of the records sent so far, modulo 2^32
}

func (sw *streamWriter) writeHistory(blocks []*block, open []byte) error {
	if sw.gzip {
		if err := sw.write(gzipHeader); err != nil {
			return err
		}
	}
	for _, b := range blocks {
		if err := sw.writeBlock(b); err != nil {
			return err
		}
	}
	return sw.writeLine(open)
}

func (sw *streamWriter) writeBlock(b *block) error {
	if !sw.gzip {
		if err := sw.rc.SetWriteDeadline(time.Now().Add(streamWriteTimeout)); err != nil {
			return err
		}
		return b.inflate(sw.w)
	}
	sw.crc = crc32Combine(sw.crc, b.crc, b.size)
	sw.size += uint32(b.size)
	return sw.write(b.data)
}

// writeLine writes lines that are not part of a history block, and makes
// sure that they reach the client at once.
func (sw *streamWriter) writeLine(lines []byte) error {
	if !sw.gzip {
		if err := sw.write(lines); err != nil {
			return err
		}
		return sw.rc.Flush()
	}
	if sw.fw == nil {
		fw, err := flate.NewWriter(sw.w, flate.BestSpeed)
		if err != nil {
			panic(err)
		}
		sw.fw = fw
	}
	sw.crc = crc32.Update(sw.crc, crc32.IEEETable, lines)
	sw.size += uint32(len(lines))
	if err := sw.rc.SetWriteDeadline(time.Now().Add(streamWriteTimeout)); err != nil {
		return err
	}
	if _, err := sw.fw.Write(lines); err != nil {
		return err
	}
	if err := sw.fw.Flush(); err != nil {
		return err
	}
	return sw.rc.Flush()
}

// finish ends the stream, so that a client of a gzip stream sees a complete
// stream and not a truncated one.
func (sw *streamWriter) finish() error {
	if !sw.gzip {
		return nil
	}
	if err := sw.rc.SetWriteDeadline(time.Now().Add(streamWriteTimeout)); err != nil {
		return err
	}
	if sw.fw != nil {
		if err := sw.fw.Close(); err != nil {
			return err
		}
	} else if _, err := sw.w.Write(deflateFinal); err != nil {
		return err
	}
	if _, err := sw.w.Write(appendGzipTrailer(nil, sw.crc, sw.size)); err != nil {
		return err
	}
	return sw.rc.Flush()
}

func (sw *streamWriter) write(b []byte) error {
	if err := sw.rc.SetWriteDeadline(time.Now().Add(streamWriteTimeout)); err != nil {
		return err
	}
	_, err := sw.w.Write(b)
	return err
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
<tr><th>HTTP stream clients</th><td>{{.Status.StreamClients}} (in-memory history: {{.Status.HistoryBlocks}} blocks, {{.Status.HistoryBytes}} bytes)</td></tr>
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
