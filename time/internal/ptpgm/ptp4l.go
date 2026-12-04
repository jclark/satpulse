package ptpgm

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"syscall"
	"time"

	"github.com/jclark/satpulse/time/lib/pmc"
	"github.com/jclark/satpulse/time/lib/ptpmsg"
)

// Time to send and receive a PTP management message to/from ptp4l.
const ptp4lTimeout = time.Second / 10

const updateRetryInterval = 30 * time.Second

// PTP4LSetter is a Setter that sets the grandmaster settings of ptp4l
// using the PTP management protocol.
type PTP4LSetter struct {
	mailbox chan ptpmsg.GrandmasterSettings
	done    chan struct{}
}

// NewPTP4LSetter creates a PTP4LSetter and starts its PTP4LWorker goroutine.
// The PTP4LSetter owns client.
func NewPTP4LSetter(client *pmc.Client, lg *slog.Logger) *PTP4LSetter {
	s := &PTP4LSetter{mailbox: make(chan ptpmsg.GrandmasterSettings, 1), done: make(chan struct{})}
	go func() {
		PTP4LWorker(client, s.mailbox, lg)
		close(s.done)
	}()
	return s
}

// Set implements Setter. The settings replace any that the worker has not yet taken.
func (s *PTP4LSetter) Set(gs ptpmsg.GrandmasterSettings) {
	for {
		select {
		case s.mailbox <- gs:
			return
		case <-s.mailbox:
		}
	}
}

// Close implements Setter. It waits for the worker to exit, which takes at most
// the operation in progress and one more.
func (s *PTP4LSetter) Close() {
	close(s.mailbox)
	<-s.done
}

// PTP4LWorker sets the settings it receives from mailbox in ptp4l.
// It retries settings that could not be set every 30 seconds, until they are set
// or newer settings arrive. When mailbox is closed, it tries once more if the last
// settings have not been set, and then returns. The sender must not block on mailbox.
func PTP4LWorker(client *pmc.Client, mailbox <-chan ptpmsg.GrandmasterSettings, lg *slog.Logger) {
	// This doesn't take a context because settings are sent after the context is canceled,
	// to set ptp4l to a non-synced state.
	lg.Debug("the PTP management goroutine has started")
	w := ptp4lWorker{client: client, lg: lg, sockOK: true}
	var gs ptpmsg.GrandmasterSettings
	var retry <-chan time.Time
	unset, closed := false, false
	for !closed {
		select {
		case v, ok := <-mailbox:
			if !ok {
				closed = true
				if !unset {
					continue
				}
			} else {
				gs = v
			}
		case <-retry:
		}
		// Take newer settings, and notice closure, before starting, so that
		// settings taken after closure are not tried again.
		gs, closed = drain(mailbox, gs, closed)
		unset = !w.set(gs)
		retry = nil
		if unset {
			retry = time.After(updateRetryInterval)
		}
	}
	lg.Debug("the PTP4L worker is about to close the PTP management client")
	err := client.Close()
	if err != nil {
		lg.Warn("error while closing the PTP management client", "err", err)
	}
	lg.Debug("the PTP4L worker is about to exit")
}

func drain(mailbox <-chan ptpmsg.GrandmasterSettings, gs ptpmsg.GrandmasterSettings, closed bool) (ptpmsg.GrandmasterSettings, bool) {
	for !closed {
		select {
		case v, ok := <-mailbox:
			if !ok {
				closed = true
			} else {
				gs = v
			}
		default:
			return gs, closed
		}
	}
	return gs, closed
}

type ptp4lWorker struct {
	client *pmc.Client
	lg     *slog.Logger
	sockOK bool
}

// set sets gs in ptp4l, logging the outcome, and reports whether it succeeded.
func (w *ptp4lWorker) set(gs ptpmsg.GrandmasterSettings) bool {
	client := w.client
	tStart := time.Now()
	client.T.Conn.SetDeadline(tStart.Add(ptp4lTimeout))
	err := sendRecv(client, gs)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) {
			if w.sockOK {
				w.lg.Info("the ptp4l management socket is not ready", "path", client.T.RemoteAddr)
				w.sockOK = false
			}
		} else if errors.Is(err, os.ErrDeadlineExceeded) && w.sockOK {
			w.lg.Info("timeout on ptp4l management socket", "path", client.T.RemoteAddr)
		} else {
			w.lg.Warn("error while updating the PTP grandmaster using PTP management protocol", "err", err)
		}
		return false
	}
	if !w.sockOK {
		w.lg.Info("the ptp4l management socket has become ready", "path", client.T.RemoteAddr)
		w.sockOK = true
	}
	w.lg.Info("successfully updated the grandmaster using the PTP managment protocol", "clockClass", gs.ClockQuality.ClockClass, "clockAccuracy", gs.ClockQuality.ClockAccuracy,
		"utcOffset", gs.UTCOffset, "timeFlags", gs.TimeFlags, "responseTime", time.Since(tStart))
	return true
}

func sendRecv(client *pmc.Client, gs ptpmsg.GrandmasterSettings) error {
	msg := pmc.NewMgmtSetMsg(pmc.GrandmasterSettings(gs))
	seqid, err := client.Send(msg)
	if err != nil {
		return err
	}
	respMsg, err := client.Recv(seqid)
	if err != nil {
		return err
	}
	switch respMsg := respMsg.(type) {
	case *pmc.MgmtErrorStatusMsg:
		return fmt.Errorf("PTP management error while updating grandmaster: %s", respMsg.V.MgmtErrorID.String())
	case *pmc.GrandmasterSettingsMsg:
		return nil
	}
	return fmt.Errorf("unexpected PTP management response type: %T", respMsg)
}
