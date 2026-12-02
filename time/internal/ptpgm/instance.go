package ptpgm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
	"github.com/jclark/satpulse/time/lib/ptp"
)

// EventRx receives PTP event messages with hardware RX timestamps.
type EventRx interface {
	Read(b []byte) (n int, ts ptime.Time, from netip.AddrPort, err error)
	Close() error
}

// SyncTx transmits PTP Sync messages and returns their hardware TX timestamps.
type SyncTx interface {
	WriteTimestamped(ctx context.Context, b []byte, timeout time.Duration) (ptime.Time, error)
	Close() error
}

// GeneralTx transmits PTP general messages (Follow_Up, Delay_Resp, Announce).
type GeneralTx interface {
	Write(b []byte) (int, error)
	Close() error
}

// Net holds the transports for one period during which the network is up.
type Net struct {
	Rx  EventRx
	Tx  SyncTx
	Gen GeneralTx
}

// NetEvent tells InstanceWorker that the network has come up, when Net is
// non-nil, or has gone down, when Net is nil. InstanceWorker takes ownership
// of the transports in Net. If Done is non-nil, InstanceWorker closes it once
// it has handled the event; for the network going down, that is once the
// transports of the previous event have been closed.
type NetEvent struct {
	Net  *Net
	Done chan<- struct{}
}

// InstanceWorker runs inst until ctx is canceled: it answers management
// requests on mgmt for the whole run, and serves PTP on the network whenever
// netCh says the network is up. It is the only goroutine that uses inst. It
// takes ownership of mgmt and closes it before returning, after all the
// goroutines it started have exited.
func InstanceWorker(ctx context.Context, inst *ptp.Instance, mgmt net.PacketConn, netCh <-chan NetEvent, txTimestampTimeout time.Duration, lg *slog.Logger) {
	w := &instanceWorker{ctx: ctx, inst: inst, txTimestampTimeout: txTimestampTimeout, lg: lg}
	stop := context.AfterFunc(ctx, func() { _ = mgmt.Close() })
	defer func() {
		stop()
		_ = mgmt.Close()
	}()
	mgmtReqs := make(chan []byte)
	mgmtReplies := make(chan []byte, 1)
	w.wg.Go(func() { runMgmtReader(ctx, mgmt, mgmtReqs, mgmtReplies, lg) })
	timer := time.NewTimer(0)
	timer.Stop()
	for {
		var rxCh chan rxPacket
		var syncResults chan syncResult
		if w.sess != nil {
			rxCh, syncResults = w.sess.rxCh, w.sess.syncResults
		}
		select {
		case <-ctx.Done():
			if w.sess != nil {
				w.sess.stop()
				w.sess.wg.Wait()
			}
			w.wg.Wait()
			return
		case req := <-mgmtReqs:
			mgmtReplies <- w.handleMgmt(req)
		case ev := <-netCh:
			w.handleNetEvent(ev)
		case pkt := <-rxCh:
			w.dispatch(inst.EventMessage(pkt.data, pkt.ts))
		case res := <-syncResults:
			if res.err != nil {
				w.syncErrLog.warn(lg, "Sync TX timestamp failed; skipping Follow_Up", res.err)
			}
			w.dispatch(inst.SyncTimestamp(res.seq, res.ts, res.err == nil))
		case <-timer.C:
			w.dispatch(inst.Tick(time.Now()))
		}
		if next := inst.Next(); next.IsZero() {
			timer.Stop()
		} else {
			timer.Reset(time.Until(next))
		}
	}
}

type instanceWorker struct {
	ctx                context.Context
	wg                 sync.WaitGroup // goroutines other than those of sess
	inst               *ptp.Instance
	txTimestampTimeout time.Duration
	lg                 *slog.Logger
	sess               *netSession // nil while the network is down
	syncErrLog         logRateLimiter
	dropLog            logRateLimiter
}

// netSession holds the goroutines and channels for one period during which
// the network is up. Its goroutines exit when its context is canceled; the
// loop stops reading its channels then, so each send to the loop also
// selects on the context.
type netSession struct {
	cancel      context.CancelFunc
	rx          EventRx
	wg          sync.WaitGroup
	rxCh        chan rxPacket
	syncCh      chan syncRequest
	syncResults chan syncResult
	genCh       chan []byte
}

type rxPacket struct {
	data []byte
	ts   ptime.Time
}

type syncRequest struct {
	data []byte
	seq  uint16
}

type syncResult struct {
	seq uint16
	ts  ptime.Time
	err error
}

const (
	maxMgmtSize  = 2048
	maxEventSize = 1500
	// genQueueLen is the number of general messages that can wait to be sent.
	genQueueLen = 64
)

func (w *instanceWorker) handleMgmt(req []byte) []byte {
	reply, changed, err := w.inst.Management(req)
	if err != nil {
		w.lg.Debug("ignoring invalid management message", "err", err)
		return nil
	}
	if changed {
		gs := w.inst.GrandmasterSettings()
		w.lg.Info("updated grandmaster settings",
			"clockClass", gs.ClockQuality.ClockClass,
			"clockAccuracy", gs.ClockQuality.ClockAccuracy.String(),
			"offsetScaledLogVariance", fmt.Sprintf("0x%04x", gs.ClockQuality.OffsetScaledLogVariance),
			"timeSource", gs.TimeSource.String(),
			"timeFlags", fmt.Sprintf("0x%02x", uint8(gs.TimeFlags)))
	}
	return reply
}

func (w *instanceWorker) handleNetEvent(ev NetEvent) {
	if ev.Net == nil {
		w.inst.NetworkDown()
		sess := w.sess
		w.sess = nil
		if sess == nil {
			if ev.Done != nil {
				close(ev.Done)
			}
			return
		}
		sess.stop()
		// Waiting here would stop the loop answering management requests,
		// so wait in another goroutine.
		w.wg.Go(func() {
			sess.wg.Wait()
			if ev.Done != nil {
				close(ev.Done)
			}
		})
		return
	}
	if w.sess != nil {
		panic("ptpgm: network up while already up")
	}
	w.sess = w.startSession(ev.Net)
	w.dispatch(w.inst.NetworkUp(time.Now()))
	if ev.Done != nil {
		close(ev.Done)
	}
}

func (w *instanceWorker) startSession(n *Net) *netSession {
	ctx, cancel := context.WithCancel(w.ctx)
	s := &netSession{
		cancel: cancel,
		rx:     n.Rx,
		rxCh:   make(chan rxPacket),
		// At most one Sync is outstanding, but after sending a result the
		// transmitter may not be back at its receive when the next Sync is
		// dispatched.
		syncCh:      make(chan syncRequest, 1),
		syncResults: make(chan syncResult),
		genCh:       make(chan []byte, genQueueLen),
	}
	s.wg.Go(func() { runReceiver(ctx, n.Rx, s.rxCh, w.lg) })
	s.wg.Go(func() { runSyncTx(ctx, n.Tx, w.txTimestampTimeout, s.syncCh, s.syncResults) })
	s.wg.Go(func() { runGeneralTx(ctx, n.Gen, s.genCh, w.lg) })
	return s
}

// stop cancels the session's goroutines and closes the EventRx to unblock
// the receiver. The other transports are closed by their goroutines.
func (s *netSession) stop() {
	s.cancel()
	_ = s.rx.Close()
}

// dispatch hands the messages in out to the session's goroutines without
// blocking.
func (w *instanceWorker) dispatch(out ptp.Output) {
	s := w.sess
	if s == nil {
		return
	}
	if out.Sync != nil {
		select {
		case s.syncCh <- syncRequest{data: out.Sync, seq: out.SyncSeq}:
		default:
			w.dropLog.warn(w.lg, "dropped Sync", errors.New("Sync transmitter busy"))
			w.dispatch(w.inst.SyncTimestamp(out.SyncSeq, 0, false))
		}
	}
	for _, b := range out.General {
		select {
		case s.genCh <- b:
		default:
			w.dropLog.warn(w.lg, "dropped general message", errors.New("send queue full"))
		}
	}
}

func runMgmtReader(ctx context.Context, mgmt net.PacketConn, reqs chan<- []byte, replies <-chan []byte, lg *slog.Logger) {
	buf := make([]byte, maxMgmtSize)
	var errLog logRateLimiter
	for {
		n, addr, err := mgmt.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			errLog.warn(lg, "error reading management socket", err)
			continue
		}
		select {
		case reqs <- slices.Clone(buf[:n]):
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
		if _, err := mgmt.WriteTo(reply, addr); err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			errLog.warn(lg, "error replying on management socket", err)
		}
	}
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

// runSyncTx sends each Sync and reports its TX timestamp. It alone uses tx,
// and closes it before returning.
func runSyncTx(ctx context.Context, tx SyncTx, timeout time.Duration, reqs <-chan syncRequest, results chan<- syncResult) {
	defer func() { _ = tx.Close() }()
	for {
		var req syncRequest
		select {
		case req = <-reqs:
		case <-ctx.Done():
			return
		}
		ts, err := tx.WriteTimestamped(ctx, req.data, timeout)
		select {
		case results <- syncResult{seq: req.seq, ts: ts, err: err}:
		case <-ctx.Done():
			return
		}
	}
}

// runGeneralTx sends general messages, and closes gen before returning.
func runGeneralTx(ctx context.Context, gen GeneralTx, msgs <-chan []byte, lg *slog.Logger) {
	defer func() { _ = gen.Close() }()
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

const logRateLimitInterval = 10 * time.Second

type logRateLimiter struct {
	last       time.Time
	suppressed int
}

func (l *logRateLimiter) warn(lg *slog.Logger, msg string, err error) {
	now := time.Now()
	if !l.last.IsZero() && now.Sub(l.last) < logRateLimitInterval {
		l.suppressed++
		return
	}
	if l.suppressed > 0 {
		lg.Warn(msg, "err", err, "suppressed", l.suppressed)
		l.suppressed = 0
	} else {
		lg.Warn(msg, "err", err)
	}
	l.last = now
}
