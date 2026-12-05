package ptpgm

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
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
// timestamps, and the general socket. ReopenTx, which must not be nil, opens
// a new socket for sending Sync, for when the kernel does not support
// explicit TX timestamp keys and a Sync fails (see txts).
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
//
// A general message, once queued, is always sent: the loop stops taking
// event messages while the general writer's queue is nearly full, so that
// excess Delay_Reqs are dropped by the kernel on receipt rather than their
// Delay_Resps dropped here, and the rest of the queue is kept for Follow_Up
// and Announce.
type netSession struct {
	cancel     context.CancelFunc
	rx         EventRx
	wg         sync.WaitGroup
	rxCh       chan rxPacket
	syncs      *txts.Sender
	syncEvents chan txts.Event
	genCh      chan []byte
	queued     uint64        // general messages queued; used only by the loop
	followUp   uint64        // queued as it was after the last Follow_Up
	written    atomic.Uint64 // general messages the writer has finished with
	wrote      chan struct{} // signaled after each general message is written
}

type rxPacket struct {
	data []byte
	ts   ptime.Time
}

const (
	maxEventSize = 1500
	// genQueueLen is the number of general messages that can wait to be sent.
	genQueueLen = 64
	// genReserve is the part of the queue kept for Follow_Up and Announce,
	// each queued at most once an interval, by not taking event messages,
	// each of which may need a Delay_Resp.
	genReserve = 8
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
		wrote:      make(chan struct{}, 1),
	}
	s.wg.Go(func() { runReceiver(ctx, n.Rx, s.rxCh, lg) })
	s.wg.Go(func() { s.syncs.Run(ctx, s.syncEvents) })
	s.wg.Go(func() { s.runGeneralWriter(ctx, n.Gen, lg) })
	return s
}

// acceptingEvents reports whether the general queue has room for a
// Delay_Resp outside the part kept for Follow_Up and Announce.
func (s *netSession) acceptingEvents() bool {
	return len(s.genCh) < genQueueLen-genReserve
}

// sendSync hands a Sync to the Sync sender without blocking. It returns an
// error if it could not, or if the previous Sync's Follow_Up has not yet
// been written, since a Follow_Up must be sent before the next Sync.
func (s *netSession) sendSync(seq uint16, b []byte) error {
	if s.written.Load() < s.followUp {
		return errors.New("previous Follow_Up not yet sent")
	}
	if !s.syncs.Send(seq, b) {
		return errors.New("Sync sender busy")
	}
	return nil
}

// sendFollowUp is sendGeneral for a Follow_Up.
func (s *netSession) sendFollowUp(b []byte) bool {
	if !s.sendGeneral(b) {
		return false
	}
	s.followUp = s.queued
	return true
}

// sendGeneral hands a general message to the general writer without
// blocking, and reports false if its queue is full.
func (s *netSession) sendGeneral(b []byte) bool {
	select {
	case s.genCh <- b:
		s.queued++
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
func (s *netSession) runGeneralWriter(ctx context.Context, gen GeneralTx, lg *slog.Logger) {
	stop := context.AfterFunc(ctx, func() { _ = gen.Close() })
	defer func() {
		stop()
		_ = gen.Close()
	}()
	var errLog logRateLimiter
	for {
		var b []byte
		select {
		case b = <-s.genCh:
		case <-ctx.Done():
			return
		}
		_, err := gen.Write(b)
		if err != nil && (ctx.Err() != nil || errors.Is(err, net.ErrClosed)) {
			return
		}
		s.written.Add(1)
		select {
		case s.wrote <- struct{}{}:
		default:
		}
		if err != nil {
			errLog.warn(lg, "error sending PTP general message", err)
		}
	}
}
