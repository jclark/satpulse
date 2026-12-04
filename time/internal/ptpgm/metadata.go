package ptpgm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/jclark/satpulse/time/lib/ptp"
)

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
// delivers the loss of the connection if any metadata came on it. It closes
// conn.
//
// A connection on which no metadata came was not a source of it. Since
// connections are served one at a time, the loss of the previous source has
// already been delivered, so its close changes nothing. Such connections
// include ListenMetadata's check from another PTP end.
func serveMetadataConn(ctx context.Context, conn net.Conn, events chan<- metadataEvent, lg *slog.Logger) {
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	defer conn.Close()
	lg.Info("accepted a timing metadata connection")
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, maxMetadataLine), maxMetadataLine)
	source := false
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
		source = true
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
		lg.Warn("closing the timing metadata connection", "err", err)
	}
	if ctx.Err() != nil {
		return
	}
	lg.Info("the timing metadata connection has closed")
	if !source {
		return
	}
	select {
	case events <- metadataEvent{}:
	case <-ctx.Done():
	}
}

// parseTimingMetadata parses a line of timing metadata. It ignores members
// it does not know, and returns an error if the line is not a JSON object
// with each member it knows, of the right type. Member names must match
// exactly: decoding into a struct would match them in any case.
func parseTimingMetadata(b []byte) (ptp.TimingMetadata, error) {
	var md ptp.TimingMetadata
	var obj, cq map[string]json.RawMessage
	if err := json.Unmarshal(b, &obj); err != nil {
		return ptp.TimingMetadata{}, err
	}
	err := member(obj, "clockQuality", &cq)
	if err == nil {
		q := &md.ClockQuality
		err = errors.Join(
			member(cq, "clockClass", &q.ClockClass),
			member(cq, "clockAccuracy", &q.ClockAccuracy),
			member(cq, "offsetScaledLogVariance", &q.OffsetScaledLogVariance))
	}
	err = errors.Join(err,
		member(obj, "timeTraceable", &md.TimeTraceable),
		member(obj, "frequencyTraceable", &md.FrequencyTraceable),
		member(obj, "timeSource", &md.TimeSource))
	if err != nil {
		return ptp.TimingMetadata{}, err
	}
	return md, nil
}

// member decodes the member of obj called name into v. A null value counts
// as missing, since decoding it into v would leave v unchanged.
func member(obj map[string]json.RawMessage, name string, v any) error {
	raw, ok := obj[name]
	if !ok || string(raw) == "null" {
		return fmt.Errorf("missing member %s", name)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("member %s: %w", name, err)
	}
	return nil
}
