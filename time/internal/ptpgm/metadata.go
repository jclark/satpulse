package ptpgm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/jclark/satpulse/time/lib/ptp"
	"github.com/jclark/satpulse/time/lib/ptpmsg"
)

// ListenMetadata listens for the GNSS end's timing metadata connection on
// the Unix stream socket at path. A socket already at path that refuses a
// connection is stale, and is removed first. If another process accepts the
// connection, or path is something other than a socket, it returns an
// error.
func ListenMetadata(path string) (*net.UnixListener, error) {
	fi, err := os.Lstat(path)
	if err == nil {
		if fi.Mode().Type() != fs.ModeSocket {
			return nil, fmt.Errorf("timing metadata socket %s exists and is not a socket", path)
		}
		conn, err := net.Dial("unix", path)
		if err == nil {
			conn.Close()
			return nil, fmt.Errorf("another PTP server is listening on timing metadata socket %s", path)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("checking timing metadata socket %s: %w", path, err)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("removing stale timing metadata socket %s: %w", path, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("timing metadata socket %s: %w", path, err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("listening on timing metadata socket %s: %w", path, err)
	}
	return ln, nil
}

// metadataEvent is the timing metadata from a line the GNSS end sent, or,
// when md is nil, the loss of the connection it came on.
type metadataEvent struct {
	md *ptp.TimingMetadata
}

// acceptRetryInterval is how long to wait after a failed Accept, which
// may be a transient lack of resources, before trying again.
const acceptRetryInterval = time.Second

// maxMetadataLine bounds a line of timing metadata; the GNSS end's lines
// are less than 200 bytes.
const maxMetadataLine = 1024

// runMetadataServer accepts timing metadata connections on ln and delivers
// what arrives on each to events, until ctx is canceled. It serves one
// connection at a time, and refuses another while one is open by closing
// it at once. It takes ownership of ln and closes it, and any connection,
// before returning.
func runMetadataServer(ctx context.Context, ln net.Listener, events chan<- metadataEvent, lg *slog.Logger) {
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	defer ln.Close()
	busy := make(chan struct{}, 1) // holds a token while a connection is open
	var refuseLog, acceptLog logRateLimiter
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			acceptLog.warn(lg, "error accepting a timing metadata connection", err)
			select {
			case <-time.After(acceptRetryInterval):
			case <-ctx.Done():
				return
			}
			continue
		}
		select {
		case busy <- struct{}{}:
		default:
			refuseLog.warn(lg, "refused a timing metadata connection", errors.New("another connection is open"))
			conn.Close()
			continue
		}
		wg.Go(func() {
			serveMetadataConn(ctx, conn, events, lg)
			<-busy
		})
	}
}

// serveMetadataConn delivers each line of timing metadata read from conn to
// events, until conn closes, a line is invalid or ctx is canceled, and then
// delivers the loss of the connection. It closes conn.
func serveMetadataConn(ctx context.Context, conn net.Conn, events chan<- metadataEvent, lg *slog.Logger) {
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	defer conn.Close()
	lg.Info("accepted a timing metadata connection")
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, maxMetadataLine), maxMetadataLine)
	for sc.Scan() {
		md, err := parseTimingMetadata(sc.Bytes())
		if err != nil {
			lg.Warn("closing the timing metadata connection: invalid line", "err", err)
			break
		}
		select {
		case events <- metadataEvent{md: &md}:
		case <-ctx.Done():
			return
		}
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
		lg.Warn("closing the timing metadata connection", "err", err)
	}
	if ctx.Err() != nil {
		return
	}
	lg.Info("the timing metadata connection has closed")
	select {
	case events <- metadataEvent{}:
	case <-ctx.Done():
	}
}

// metadataLine is a line of timing metadata, with a pointer for each member
// so that a missing one can be detected.
type metadataLine struct {
	ClockQuality *struct {
		ClockClass              *uint8  `json:"clockClass"`
		ClockAccuracy           *uint8  `json:"clockAccuracy"`
		OffsetScaledLogVariance *uint16 `json:"offsetScaledLogVariance"`
	} `json:"clockQuality"`
	TimeTraceable      *bool  `json:"timeTraceable"`
	FrequencyTraceable *bool  `json:"frequencyTraceable"`
	TimeSource         *uint8 `json:"timeSource"`
}

// parseTimingMetadata parses a line of timing metadata. It ignores members
// it does not know, and returns an error if the line is not a JSON object
// with each member it knows, of the right type.
func parseTimingMetadata(b []byte) (ptp.TimingMetadata, error) {
	var l metadataLine
	if err := json.Unmarshal(b, &l); err != nil {
		return ptp.TimingMetadata{}, err
	}
	cq := l.ClockQuality
	if cq == nil || cq.ClockClass == nil || cq.ClockAccuracy == nil || cq.OffsetScaledLogVariance == nil ||
		l.TimeTraceable == nil || l.FrequencyTraceable == nil || l.TimeSource == nil {
		return ptp.TimingMetadata{}, errors.New("missing member")
	}
	return ptp.TimingMetadata{
		ClockQuality: ptpmsg.ClockQuality{
			ClockClass:              *cq.ClockClass,
			ClockAccuracy:           ptpmsg.ClockAccuracy(*cq.ClockAccuracy),
			OffsetScaledLogVariance: *cq.OffsetScaledLogVariance,
		},
		TimeTraceable:      *l.TimeTraceable,
		FrequencyTraceable: *l.FrequencyTraceable,
		TimeSource:         ptpmsg.TimeSource(*l.TimeSource),
	}, nil
}
