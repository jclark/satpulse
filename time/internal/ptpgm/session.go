package ptpgm

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
	"github.com/jclark/satpulse/time/internal/txts"
)

// EventRx receives PTP event messages with hardware RX timestamps.
type EventRx interface {
	Read(b []byte) (n int, ts ptime.Time, from netip.AddrPort, err error)
	Close() error
}

// GeneralTx transmits PTP general messages (Follow_Up, Delay_Resp, Announce).
type GeneralTx interface {
	Write(b []byte) (int, error)
	Close() error
}

// Net holds the transports for one period during which the network is up:
// the event socket for receiving, the socket for sending Sync with TX
// timestamps, and the general socket. ReopenTx opens a new socket for
// sending Sync, for when the kernel does not support explicit TX timestamp
// keys and a Sync fails (see txts).
type Net struct {
	Rx       EventRx
	Tx       txts.Conn
	ReopenTx func() (txts.Conn, error)
	Gen      GeneralTx
}

// netSession runs the components that serve PTP on the network for one
// period during which it is up: the event receiver, the Sync sender and
// the general writer. Each delivers to the worker's loop on a channel; the
// loop stops reading them when it stops the session, so each send to the
// loop also selects on the session's context.
type netSession struct {
	cancel     context.CancelFunc
	rx         EventRx
	wg         sync.WaitGroup
	rxCh       chan rxPacket
	syncs      *txts.Sender
	syncEvents chan txts.Event
	genCh      chan []byte
}

type rxPacket struct {
	data []byte
	ts   ptime.Time
}

const (
	maxEventSize = 1500
	// genQueueLen is the number of general messages that can wait to be sent.
	genQueueLen = 64
)

// startNetSession starts the components on the transports in n, and takes
// ownership of them.
func startNetSession(ctx context.Context, n *Net, txTimestampTimeout time.Duration, lg *slog.Logger) *netSession {
	ctx, cancel := context.WithCancel(ctx)
	s := &netSession{
		cancel:     cancel,
		rx:         n.Rx,
		rxCh:       make(chan rxPacket),
		syncs:      txts.NewSender(n.Tx, n.ReopenTx, txTimestampTimeout, lg),
		syncEvents: make(chan txts.Event),
		genCh:      make(chan []byte, genQueueLen),
	}
	s.wg.Go(func() { runReceiver(ctx, n.Rx, s.rxCh, lg) })
	s.wg.Go(func() { s.syncs.Run(ctx, s.syncEvents) })
	s.wg.Go(func() { runGeneralWriter(ctx, n.Gen, s.genCh, lg) })
	return s
}

// sendSync hands a Sync to the Sync sender without blocking, and reports
// false if it could not.
func (s *netSession) sendSync(seq uint16, b []byte) bool {
	return s.syncs.Send(seq, b)
}

// sendGeneral hands a general message to the general writer without
// blocking, and reports false if its queue is full.
func (s *netSession) sendGeneral(b []byte) bool {
	select {
	case s.genCh <- b:
		return true
	default:
		return false
	}
}

// stop stops the session's components. It closes the EventRx to unblock the
// receiver; the general writer closes its socket when the session's context
// is canceled, which unblocks a write in progress, and the Sync sender never
// blocks in a send. Wait for them with s.wg.
func (s *netSession) stop() {
	s.cancel()
	_ = s.rx.Close()
}

func runReceiver(ctx context.Context, rx EventRx, out chan<- rxPacket, lg *slog.Logger) {
	buf := make([]byte, maxEventSize)
	var errLog logRateLimiter
	for {
		n, ts, _, err := rx.Read(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			errLog.warn(lg, "error receiving PTP event message", err)
			continue
		}
		select {
		case out <- rxPacket{data: slices.Clone(buf[:n]), ts: ts}:
		case <-ctx.Done():
			return
		}
	}
}

// runGeneralWriter sends general messages until ctx is canceled. It closes
// gen when ctx is canceled, so that a blocked write returns.
func runGeneralWriter(ctx context.Context, gen GeneralTx, msgs <-chan []byte, lg *slog.Logger) {
	stop := context.AfterFunc(ctx, func() { _ = gen.Close() })
	defer func() {
		stop()
		_ = gen.Close()
	}()
	var errLog logRateLimiter
	for {
		var b []byte
		select {
		case b = <-msgs:
		case <-ctx.Done():
			return
		}
		if _, err := gen.Write(b); err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			errLog.warn(lg, "error sending PTP general message", err)
		}
	}
}
