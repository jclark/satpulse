package ptpgm

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"slices"
	"time"
)

// mgmtRequest is a management request, to be answered on reply with the
// reply to send, or nil for none.
type mgmtRequest struct {
	data  []byte
	reply chan<- []byte
}

const (
	maxMgmtSize = 2048
	// mgmtWriteTimeout bounds a reply's write, so that a client that does
	// not read its replies cannot stop others being served.
	mgmtWriteTimeout = 100 * time.Millisecond
)

// runMgmtServer reads management requests from conn, delivers each on reqs,
// and writes the reply it gets back, until ctx is canceled. It takes
// ownership of conn and closes it before returning.
func runMgmtServer(ctx context.Context, conn net.PacketConn, reqs chan<- mgmtRequest, lg *slog.Logger) {
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer func() {
		stop()
		_ = conn.Close()
	}()
	buf := make([]byte, maxMgmtSize)
	replies := make(chan []byte, 1)
	var errLog logRateLimiter
	for {
		n, addr, err := conn.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			errLog.warn(lg, "error reading management socket", err)
			continue
		}
		select {
		case reqs <- mgmtRequest{data: slices.Clone(buf[:n]), reply: replies}:
		case <-ctx.Done():
			return
		}
		var reply []byte
		select {
		case reply = <-replies:
		case <-ctx.Done():
			return
		}
		if reply == nil {
			continue
		}
		_ = conn.SetWriteDeadline(time.Now().Add(mgmtWriteTimeout))
		if _, err := conn.WriteTo(reply, addr); err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			errLog.warn(lg, "error replying on management socket", err)
		}
	}
}
