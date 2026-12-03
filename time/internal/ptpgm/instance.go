package ptpgm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/jclark/satpulse/time/internal/txts"
	"github.com/jclark/satpulse/time/lib/ptp"
)

// NetEvent tells InstanceWorker that the network has come up, when Net is
// non-nil, or has gone down, when Net is nil. InstanceWorker takes ownership
// of the transports in Net. If Done is non-nil, InstanceWorker closes it once
// it has handled the event; for the network going down, that is once the
// transports of the previous event have been closed.
type NetEvent struct {
	Net  *Net
	Done chan<- struct{}
}

type instanceWorker struct {
	ctx                context.Context
	wg                 sync.WaitGroup // components other than those of sess
	inst               *ptp.Instance
	txTimestampTimeout time.Duration
	lg                 *slog.Logger
	sess               *netSession // nil while the network is down
	syncErrLog         logRateLimiter
	syncDropLog        logRateLimiter
	genDropLog         logRateLimiter
}

// InstanceWorker runs inst until ctx is canceled: it answers management
// requests on mgmt for the whole run, and serves PTP on the network whenever
// netCh says the network is up, waiting up to txTimestampTimeout for each
// Sync's TX timestamp. Its loop is the only goroutine that uses inst, and
// only routes: events from its components go to inst, and the messages inst
// returns go to the network session. It takes ownership of mgmt and closes
// it before returning, after all its components have stopped.
func InstanceWorker(ctx context.Context, inst *ptp.Instance, mgmt net.PacketConn, netCh <-chan NetEvent, txTimestampTimeout time.Duration, lg *slog.Logger) {
	w := &instanceWorker{ctx: ctx, inst: inst, txTimestampTimeout: txTimestampTimeout, lg: lg}
	mgmtReqs := make(chan mgmtRequest)
	w.wg.Go(func() { runMgmtServer(ctx, mgmt, mgmtReqs, lg) })
	timer := time.NewTimer(0)
	timer.Stop()
	for {
		var rxCh chan rxPacket
		var syncEvents chan txts.Event
		var wrote chan struct{}
		if s := w.sess; s != nil {
			syncEvents = s.syncEvents
			if s.acceptingEvents() {
				rxCh = s.rxCh
			} else {
				wrote = s.wrote
			}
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
			req.reply <- w.handleMgmt(req.data)
		case ev := <-netCh:
			w.handleNetEvent(ev)
		case pkt := <-rxCh:
			w.dispatch(inst.EventMessage(pkt.data, pkt.ts))
		case <-wrote:
			// The general queue may have room for event messages again.
		case ev := <-syncEvents:
			if ev.NotSent {
				w.syncErrLog.warn(lg, "could not send Sync", ev.Err)
				inst.SyncNotSent(ev.ID)
			} else if ev.Err != nil {
				w.syncErrLog.warn(lg, "no TX timestamp for Sync; skipping Follow_Up", ev.Err)
				inst.SyncFailed(ev.ID)
			} else {
				w.dispatch(inst.SyncTimestamp(ev.ID, ev.TS))
			}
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
	w.sess = startNetSession(w.ctx, ev.Net, w.txTimestampTimeout, w.lg)
	w.dispatch(w.inst.NetworkUp(time.Now()))
	if ev.Done != nil {
		close(ev.Done)
	}
}

// dispatch hands the messages in out to the network session, without
// blocking.
func (w *instanceWorker) dispatch(out ptp.Output) {
	s := w.sess
	if s == nil {
		return
	}
	if out.Sync != nil {
		if err := s.sendSync(out.SyncSeq, out.Sync); err != nil {
			w.syncDropLog.warn(w.lg, "skipped Sync", err)
			w.inst.SyncNotSent(out.SyncSeq)
		}
	}
	if out.FollowUp != nil && !s.sendFollowUp(out.FollowUp) {
		w.genDropLog.warn(w.lg, "dropped general message", errors.New("send queue full"))
	}
	if out.Announce != nil && !s.sendGeneral(out.Announce) {
		w.genDropLog.warn(w.lg, "dropped general message", errors.New("send queue full"))
		w.inst.AnnounceNotSent()
	}
	for _, b := range out.General {
		if !s.sendGeneral(b) {
			w.genDropLog.warn(w.lg, "dropped general message", errors.New("send queue full"))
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
