package ptpd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
	"github.com/jclark/satpulse/time/lib/pmc"
	"github.com/jclark/satpulse/time/lib/ptpmsg"
)

const (
	fixedUTCOffset = 37
	portNumber     = 1

	logRateLimitInterval = 10 * time.Second
)

// EventRx receives PTP event messages (Delay_Req) with hardware RX timestamps.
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

// Server is a minimal PTP grandmaster server.
type Server struct {
	cfg         ResolvedConfig
	lg          *slog.Logger
	gm          atomic.Pointer[pmc.GrandmasterSettings]
	syncSeq     uint16
	announceSeq uint16
}

// InitialGrandmasterSettings returns the settings advertised before satpulsed
// sends its first GRANDMASTER_SETTINGS_NP update.
func InitialGrandmasterSettings() pmc.GrandmasterSettings {
	return pmc.GrandmasterSettings{
		ClockQuality: ptpmsg.ClockQuality{
			ClockClass:              ptpmsg.ClockClassDegradedA,
			ClockAccuracy:           ptpmsg.ClockAccuracyUnknown,
			OffsetScaledLogVariance: ptpmsg.OffsetScaledLogVarianceUnknown,
		},
		UTCOffset:  fixedUTCOffset,
		TimeFlags:  ptpmsg.CurrentUTCOffsetValid | ptpmsg.PTPTimescale,
		TimeSource: ptpmsg.TimeSourceInternalOscillator,
	}
}

// NewServer constructs a PTP server with the resolved configuration.
func NewServer(cfg ResolvedConfig, lg *slog.Logger) *Server {
	s := &Server{
		cfg: cfg,
		lg:  lg,
	}
	initGS := InitialGrandmasterSettings()
	s.gm.Store(&initGS)
	return s
}

func (s *Server) sourcePort() ptpmsg.PortIdentity {
	return ptpmsg.PortIdentity{
		ClockIdentity: s.cfg.ClockIdentity,
		PortNumber:    portNumber,
	}
}

// GrandmasterSettings returns the currently stored grandmaster settings.
func (s *Server) GrandmasterSettings() pmc.GrandmasterSettings {
	return *s.gm.Load()
}

// sanitizeGrandmasterSettings enforces fixed UTC offset (37 s, valid) and clears
// leap flags so GET and Announce always agree.
func sanitizeGrandmasterSettings(gs pmc.GrandmasterSettings) pmc.GrandmasterSettings {
	gs.UTCOffset = fixedUTCOffset
	gs.TimeFlags &^= ptpmsg.Leap59 | ptpmsg.Leap61
	gs.TimeFlags |= ptpmsg.CurrentUTCOffsetValid
	return gs
}

func (s *Server) initHeader(h *ptpmsg.Header, mt ptpmsg.MessageType, length uint16) {
	h.Init(mt, s.cfg.PTPMinorVersion, length)
	h.SetMajorSdoID(s.cfg.MajorSdoID)
	h.DomainNumber = s.cfg.DomainNumber
	h.MinorSdoID = s.cfg.MinorSdoID
	h.SourcePortIdentity = s.sourcePort()
}

func (s *Server) buildSync(seq uint16) ([]byte, error) {
	var m ptpmsg.SyncMsg
	s.initHeader(&m.Header, ptpmsg.MessageTypeSync, ptpmsg.SyncLength)
	m.FlagField = ptpmsg.FlagTwoStep
	m.SequenceID = seq
	m.SetLogMessageInterval(s.cfg.LogSyncInterval)
	return m.MarshalBinary()
}

func (s *Server) buildFollowUp(seq uint16, txTS ptime.Time) ([]byte, error) {
	var m ptpmsg.FollowUpMsg
	s.initHeader(&m.Header, ptpmsg.MessageTypeFollowUp, ptpmsg.FollowUpLength)
	m.SequenceID = seq
	m.SetLogMessageInterval(s.cfg.LogSyncInterval)
	m.PreciseOriginTimestamp = ptpmsg.TimestampFromTime(txTS.Add(s.cfg.EgressLatency))
	return m.MarshalBinary()
}

func (s *Server) buildDelayResp(req *ptpmsg.DelayReqMsg, rxTS ptime.Time) ([]byte, error) {
	var m ptpmsg.DelayRespMsg
	s.initHeader(&m.Header, ptpmsg.MessageTypeDelayResp, ptpmsg.DelayRespLength)
	m.DomainNumber = req.DomainNumber
	m.CorrectionField = req.CorrectionField
	m.SequenceID = req.SequenceID
	m.SetLogMessageInterval(s.cfg.LogMinDelayReqInterval)
	m.ReceiveTimestamp = ptpmsg.TimestampFromTime(rxTS.Add(-s.cfg.IngressLatency))
	m.RequestingPortIdentity = req.SourcePortIdentity
	return m.MarshalBinary()
}

func (s *Server) buildAnnounce(seq uint16, gs pmc.GrandmasterSettings) ([]byte, error) {
	var m ptpmsg.AnnounceMsg
	s.initHeader(&m.Header, ptpmsg.MessageTypeAnnounce, ptpmsg.AnnounceLength)
	m.SetTimeFlags(gs.TimeFlags)
	m.SequenceID = seq
	m.SetLogMessageInterval(s.cfg.LogAnnounceInterval)
	m.CurrentUTCOffset = gs.UTCOffset
	m.GrandmasterPriority1 = s.cfg.Priority1
	m.GrandmasterClockQuality = gs.ClockQuality
	m.GrandmasterPriority2 = s.cfg.Priority2
	m.GrandmasterIdentity = s.cfg.ClockIdentity
	m.StepsRemoved = 0
	m.TimeSource = gs.TimeSource
	return m.MarshalBinary()
}

func (s *Server) matchDomain(h *ptpmsg.Header) bool {
	return h.DomainNumber == s.cfg.DomainNumber &&
		h.MajorSdoID() == s.cfg.MajorSdoID &&
		h.MinorSdoID == s.cfg.MinorSdoID
}

// HandleMgmt processes a management request and returns the encoded reply,
// or nil if there is none. It supports GET and SET of
// GRANDMASTER_SETTINGS_NP, which is what satpulsed uses with ptp4l, and
// answers any other management ID with NO_SUCH_ID.
func (s *Server) HandleMgmt(data []byte) ([]byte, error) {
	req, mid, err := pmc.UnmarshalMgmtPrefix(data)
	if err != nil {
		return nil, err
	}
	if req.ActionField == pmc.ActionResponse || req.ActionField == pmc.ActionAcknowledge {
		return nil, nil
	}
	if mid != pmc.MIDGrandmasterSettings {
		return pmc.NewMgmtErrorResponseMsg(req, s.sourcePort(), pmc.MEIDNoSuchID, mid).MarshalBinary()
	}
	switch req.ActionField {
	case pmc.ActionGet:
		return pmc.NewMgmtResponseMsg(req, s.sourcePort(), s.GrandmasterSettings()).MarshalBinary()
	case pmc.ActionSet:
		msg, err := pmc.UnmarshalMgmtMsg(data)
		if err != nil {
			return nil, err
		}
		stored := sanitizeGrandmasterSettings(msg.(*pmc.GrandmasterSettingsMsg).V.Data)
		if prev := s.gm.Swap(&stored); *prev != stored {
			s.lg.Info("updated grandmaster settings",
				"clockClass", stored.ClockQuality.ClockClass,
				"clockAccuracy", stored.ClockQuality.ClockAccuracy.String(),
				"offsetScaledLogVariance", fmt.Sprintf("0x%04x", stored.ClockQuality.OffsetScaledLogVariance),
				"timeSource", stored.TimeSource.String(),
				"timeFlags", fmt.Sprintf("0x%02x", uint8(stored.TimeFlags)))
		}
		return pmc.NewMgmtResponseMsg(req, s.sourcePort(), stored).MarshalBinary()
	default:
		return pmc.NewMgmtErrorResponseMsg(req, s.sourcePort(), pmc.MEIDNotSupported, mid).MarshalBinary()
	}
}

// RunNet serves PTP on the network: it runs the receiver, Sync and Announce
// goroutines until ctx is canceled and they have exited. It takes ownership
// of rx, tx and gen, and closes them before returning.
func (s *Server) RunNet(ctx context.Context, rx EventRx, tx SyncTx, gen GeneralTx) {
	// Closing rx unblocks the receiver; the Sync goroutine sees ctx itself.
	stop := context.AfterFunc(ctx, func() { _ = rx.Close() })
	var wg sync.WaitGroup
	wg.Go(func() { s.runReceiver(ctx, rx, gen) })
	wg.Go(func() { s.runSync(ctx, tx, gen) })
	wg.Go(func() { s.runAnnounce(ctx, gen) })
	wg.Wait()
	stop()
	_ = rx.Close()
	_ = gen.Close()
}

func (s *Server) runReceiver(ctx context.Context, rx EventRx, gen GeneralTx) {
	buf := make([]byte, 1500)
	var rxErrLog, txErrLog logRateLimiter
	for {
		n, rxTS, _, err := rx.Read(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			rxErrLog.warn(s.lg, "error receiving PTP event message", err)
			continue
		}
		req, err := ptpmsg.UnmarshalDelayReq(buf[:n])
		if err != nil {
			// Ignore non-Delay_Req traffic (e.g. other PTP messages on port 319).
			continue
		}
		if !s.matchDomain(&req.Header) {
			continue
		}
		resp, err := s.buildDelayResp(req, rxTS)
		if err != nil {
			txErrLog.warn(s.lg, "error building Delay_Resp", err)
			continue
		}
		if _, err := gen.Write(resp); err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			txErrLog.warn(s.lg, "error sending Delay_Resp", err)
		}
	}
}

func (s *Server) runSync(ctx context.Context, tx SyncTx, gen GeneralTx) {
	defer func() {
		_ = tx.Close()
	}()
	ticker := time.NewTicker(s.cfg.SyncInterval)
	defer ticker.Stop()

	var syncErrLog, followUpErrLog logRateLimiter
	sendOne := func() {
		seq := s.syncSeq
		syncPkt, err := s.buildSync(seq)
		if err != nil {
			syncErrLog.warn(s.lg, "error building Sync", err)
			return
		}
		txTS, err := tx.WriteTimestamped(ctx, syncPkt, s.cfg.TxTimestampTimeout)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			syncErrLog.warn(s.lg, "Sync TX timestamp failed; skipping Follow_Up", err)
			s.syncSeq++
			return
		}
		fuPkt, err := s.buildFollowUp(seq, txTS)
		s.syncSeq++
		if err != nil {
			followUpErrLog.warn(s.lg, "error building Follow_Up", err)
			return
		}
		if _, err := gen.Write(fuPkt); err != nil {
			if ctx.Err() != nil {
				return
			}
			followUpErrLog.warn(s.lg, "error sending Follow_Up", err)
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sendOne()
		}
	}
}

func (s *Server) runAnnounce(ctx context.Context, gen GeneralTx) {
	ticker := time.NewTicker(s.cfg.AnnounceInterval)
	defer ticker.Stop()

	var errLog logRateLimiter
	sendOne := func() {
		pkt, err := s.buildAnnounce(s.announceSeq, s.GrandmasterSettings())
		s.announceSeq++
		if err != nil {
			errLog.warn(s.lg, "error building Announce", err)
			return
		}
		if _, err := gen.Write(pkt); err != nil {
			if ctx.Err() != nil {
				return
			}
			errLog.warn(s.lg, "error sending Announce", err)
		}
	}

	sendOne()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sendOne()
		}
	}
}

// RunMgmt answers management requests on mgmt until ctx is canceled. It
// takes ownership of mgmt and closes it before returning.
func (s *Server) RunMgmt(ctx context.Context, mgmt net.PacketConn) {
	stop := context.AfterFunc(ctx, func() { _ = mgmt.Close() })
	defer func() {
		stop()
		_ = mgmt.Close()
	}()
	buf := make([]byte, 2048)
	var errLog logRateLimiter
	for {
		n, addr, err := mgmt.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			errLog.warn(s.lg, "error reading management socket", err)
			continue
		}
		reply, err := s.HandleMgmt(buf[:n])
		if err != nil {
			s.lg.Debug("ignoring invalid management message", "err", err)
			continue
		}
		if reply == nil {
			continue
		}
		if _, err := mgmt.WriteTo(reply, addr); err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			errLog.warn(s.lg, "error replying on management socket", err)
		}
	}
}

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
