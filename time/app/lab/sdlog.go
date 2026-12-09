package lab

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync"
)

// Syslog severity levels (RFC 5424).
const (
	syslogCrit    = 2
	syslogErr     = 3
	syslogWarning = 4
	syslogNotice  = 5
	syslogInfo    = 6
	syslogDebug   = 7
)

type sdHandler struct {
	handler slog.Handler
	shared  *sdShared
}

type sdShared struct {
	mu  sync.Mutex
	w   io.Writer
	buf bytes.Buffer
}

func newSdHandler(minLevel slog.Level, w io.Writer) slog.Handler {
	shared := &sdShared{w: w}
	opts := slog.HandlerOptions{
		Level: minLevel,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			switch a.Key {
			case slog.TimeKey, slog.LevelKey, slog.MessageKey:
				return slog.Attr{}
			}
			return a
		},
	}
	return &sdHandler{
		handler: slog.NewTextHandler(&shared.buf, &opts),
		shared:  shared,
	}
}

func (h *sdHandler) Enabled(c context.Context, level slog.Level) bool {
	return h.handler.Enabled(c, level)
}

func (h *sdHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &sdHandler{handler: h.handler.WithAttrs(attrs), shared: h.shared}
}

func (h *sdHandler) WithGroup(name string) slog.Handler {
	return &sdHandler{handler: h.handler.WithGroup(name), shared: h.shared}
}

func (h *sdHandler) Handle(c context.Context, r slog.Record) error {
	line := []byte(fmt.Sprintf("<%d>%s", syslogPriority(r.Level), r.Message))
	h.shared.mu.Lock()
	defer h.shared.mu.Unlock()
	err := h.handler.Handle(c, r)
	fields := h.shared.buf.Bytes()
	if len(fields) > 1 {
		line = append(line, ':', ' ')
	}
	line = append(line, fields...)
	h.shared.buf.Reset()
	if err != nil {
		return err
	}
	_, err = h.shared.w.Write(line)
	return err
}

func syslogPriority(level slog.Level) int {
	switch level {
	case slog.LevelDebug:
		return syslogDebug
	case slog.LevelInfo:
		return syslogInfo
	case slog.LevelWarn:
		return syslogWarning
	case slog.LevelError:
		return syslogErr
	}
	if level < slog.LevelInfo {
		return syslogDebug
	}
	if level < slog.LevelWarn {
		return syslogNotice
	}
	if level < slog.LevelError {
		return syslogErr
	}
	return syslogCrit
}
