package lab

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jclark/satpulse/gps/app/cmd"
	"github.com/jclark/satpulse/gps/app/gpscfg"
	"github.com/jclark/satpulse/gps/app/gpsio"
	"github.com/jclark/satpulse/gps/gpsprot"
	"github.com/jclark/satpulse/gps/gpsreg"
	"github.com/jclark/satpulse/gps/scan"
)

const (
	receiverSilenceTimeout = 10 * time.Second
	proxyRetryMax          = 30 * time.Second
)

var proxyRetryInitial = time.Second

// Compile-time check: serial faults surfaced by gpsio satisfy gpscfg.SerialError.
var _ gpscfg.SerialError = (*gpsio.SerialError)(nil)

type chanReceiver struct {
	chanName   string
	cfg        ChannelConfig
	vendors    []gpsreg.Vendor
	pktFormats []gpsprot.PacketFormat
	pktProcs   map[gpsprot.Tag]gpsprot.PacketProcessor
	qErr       *qErrStore

	// Populated only for owned serial receivers configured with gps.config = true.
	receiverInfo *gpsprot.ReceiverInfo
	configProps  *gpsprot.ConfigProps

	// Active connection and scan pipeline created during startup.
	conn       gpsio.Conn
	scanCancel context.CancelFunc
	scanDone   chan struct{}
	pktCh      <-chan scan.Packet
}

func openReceivers(ctx context.Context, lg *slog.Logger, cfgs []ChannelConfig) ([]*chanReceiver, error) {
	recvs := make([]*chanReceiver, len(cfgs))
	cleanup := func() {
		for _, r := range recvs {
			if r != nil {
				r.closeStartup()
			}
		}
	}
	for i := range cfgs {
		ch := &cfgs[i]
		if ch.Serial == nil && ch.TCP == nil {
			continue
		}
		r, err := openChanReceiver(ctx, lg.With("channel", ch.Name), *ch)
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("channel %q: %w", ch.Name, err)
		}
		recvs[i] = r
	}
	return recvs, nil
}

func openChanReceiver(ctx context.Context, lg *slog.Logger, ch ChannelConfig) (*chanReceiver, error) {
	vendors, err := cmd.ResolveVendors(ch.GPS.Vendor)
	if err != nil {
		return nil, err
	}
	r := &chanReceiver{
		chanName:   ch.Name,
		cfg:        ch,
		vendors:    vendors,
		pktFormats: gpsreg.CreatePacketFormats(vendors),
		pktProcs:   gpsreg.CreatePacketProcessors(vendors),
		qErr:       newQErrStore(),
	}
	if ch.Serial != nil {
		speed := 0
		if ch.Serial.Speed != nil {
			speed = *ch.Serial.Speed
		}
		conn, err := gpsio.OpenSerial(lg, ch.Serial.Device, speed)
		if err != nil {
			return nil, err
		}
		r.startScanConn(ctx, lg, conn)
		if ch.GPS.Config {
			gct, err := ch.GPS.target()
			if err != nil {
				r.closeStartup()
				return nil, err
			}
			res, err := gpscfg.Configure(ctx, lg, r.pktProcs, gpsreg.CreateConfigProtocols(vendors), gct, r.pktCh, conn)
			if err != nil {
				r.closeStartup()
				return nil, fmt.Errorf("GPS configuration failed: %w", err)
			}
			if res != nil {
				r.receiverInfo = res.ReceiverInfo
				r.configProps = res.ConfigProps
			}
		}
		return r, nil
	}
	// Read-only TCP proxy: never probe or configure.
	conn, err := gpsio.OpenTCP(ctx, ch.TCP.Address, true)
	if err != nil {
		return nil, fmt.Errorf("connect to tcp proxy %s: %w", ch.TCP.Address, err)
	}
	r.startScanConn(ctx, lg, conn)
	return r, nil
}

func (r *chanReceiver) startScanConn(ctx context.Context, lg *slog.Logger, conn gpsio.Conn) {
	scanCtx, cancel := context.WithCancel(ctx)
	pktCh := make(chan scan.Packet, 16)
	done := make(chan struct{})
	r.conn = conn
	r.scanCancel = cancel
	r.scanDone = done
	r.pktCh = pktCh
	go func() {
		defer close(done)
		gpsio.Scan(scanCtx, lg, conn, pktCh, nil, r.pktFormats)
	}()
}

// closeStartup tears down the connection and scan goroutine if startup fails
// before start() takes ownership of the lifecycle.
func (r *chanReceiver) closeStartup() {
	if r.scanCancel != nil {
		r.scanCancel()
		r.scanCancel = nil
	}
	if r.scanDone != nil {
		<-r.scanDone
		r.scanDone = nil
	}
	if r.conn != nil {
		r.conn.Close()
		r.conn = nil
	}
}

func (r *chanReceiver) start(ctx context.Context, lg *slog.Logger, wg *sync.WaitGroup, status *runStatus, onWarning func(string)) {
	chLg := lg.With("channel", r.chanName)
	if r.cfg.Serial != nil {
		wg.Go(func() {
			r.runSerial(ctx, chLg, status, onWarning)
		})
		return
	}
	wg.Go(func() {
		r.runTCP(ctx, chLg, status, onWarning)
	})
}

func (r *chanReceiver) runSerial(ctx context.Context, lg *slog.Logger, status *runStatus, onWarning func(string)) {
	defer r.closeStartup()
	r.consumePackets(ctx, lg, r.pktProcs, r.pktCh, status, onWarning)
	if ctx.Err() == nil {
		msg := fmt.Sprintf("channel %s: serial receiver stream ended (%s)", r.chanName, r.cfg.Serial.Device)
		lg.Warn(msg)
		if onWarning != nil {
			onWarning(msg)
		}
		if status != nil {
			status.setReceiverState(r.chanName, false, "stream ended")
		}
	}
}

func (r *chanReceiver) runTCP(ctx context.Context, lg *slog.Logger, status *runStatus, onWarning func(string)) {
	retry := proxyRetryInitial
	for {
		r.consumePackets(ctx, lg, r.pktProcs, r.pktCh, status, onWarning)
		r.closeStartup()
		if ctx.Err() != nil {
			return
		}
		msg := fmt.Sprintf("channel %s: disconnected from tcp proxy %s; reconnecting", r.chanName, r.cfg.TCP.Address)
		lg.Warn(msg)
		if onWarning != nil {
			onWarning(msg)
		}
		if status != nil {
			status.setReceiverState(r.chanName, false, "disconnected")
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(retry):
			}
			conn, err := gpsio.OpenTCP(ctx, r.cfg.TCP.Address, true)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				lg.Debug("tcp proxy reconnect failed", "address", r.cfg.TCP.Address, "err", err, "retryIn", retry)
				if status != nil {
					status.setReceiverState(r.chanName, false, err.Error())
				}
				retry = min(retry*2, proxyRetryMax)
				continue
			}
			lg.Info("reconnected to tcp proxy", "address", r.cfg.TCP.Address)
			if status != nil {
				status.setReceiverState(r.chanName, true, "")
			}
			retry = proxyRetryInitial
			r.pktProcs = gpsreg.CreatePacketProcessors(r.vendors)
			r.startScanConn(ctx, lg, conn)
			break
		}
	}
}

type receiverMsgHandler struct {
	gpsprot.DefaultHandler
	chanName  string
	lg        *slog.Logger
	store     *qErrStore
	status    *runStatus
	onWarning func(string)
	onTimeMsg func(time.Time)
}

func (h *receiverMsgHandler) Time(msg *gpsprot.TimeMsg, tRead time.Time) {
	if h.onTimeMsg != nil {
		h.onTimeMsg(tRead)
	}
	if h.status != nil {
		h.status.recordReceiverMsg(h.chanName, tRead)
	}
	h.store.add(h.chanName, msg, h.lg, h.onWarning)
}

func (r *chanReceiver) consumePackets(ctx context.Context, lg *slog.Logger, pktProcs map[gpsprot.Tag]gpsprot.PacketProcessor, pktCh <-chan scan.Packet, status *runStatus, onWarning func(string)) {
	lastTimeMsg := time.Time{}
	warnedSilent := false
	handler := &receiverMsgHandler{
		chanName:  r.chanName,
		lg:        lg,
		store:     r.qErr,
		status:    status,
		onWarning: onWarning,
		onTimeMsg: func(t time.Time) {
			if warnedSilent {
				lg.Info("receiver time messages resumed")
				warnedSilent = false
			}
			lastTimeMsg = t
		},
	}
	gpsprot.SetAllMsgHandlers(pktProcs, handler)
	silenceTimer := time.NewTicker(receiverSilenceTimeout / 2)
	defer silenceTimer.Stop()
	for {
		select {
		case pkt, ok := <-pktCh:
			if !ok {
				return
			}
			processPacket(lg, pktProcs, pkt)
		case now := <-silenceTimer.C:
			if !lastTimeMsg.IsZero() && !warnedSilent && now.Sub(lastTimeMsg) >= receiverSilenceTimeout {
				msg := fmt.Sprintf("channel %s: no receiver time messages for %s", r.chanName, receiverSilenceTimeout)
				lg.Warn(msg)
				if onWarning != nil {
					onWarning(msg)
				}
				warnedSilent = true
			}
		case <-ctx.Done():
			return
		}
	}
}

func processPacket(lg *slog.Logger, pktProcs map[gpsprot.Tag]gpsprot.PacketProcessor, pkt scan.Packet) {
	if pkt.IsInterPacketTimeout() {
		for _, pp := range pktProcs {
			pp.Idle(pkt.TRead)
		}
		return
	}
	if pkt.Format == nil {
		return
	}
	tag := pkt.Format.Tag()
	pp, ok := pktProcs[tag]
	if !ok {
		return
	}
	if err := pkt.ChecksumError(); err != nil {
		lg.Debug("packet checksum error", "tag", tag, "err", err)
		return
	}
	if msgID, err := pp.ProcessPacket(pkt.Data, pkt.TRead); err != nil {
		lg.Debug("error processing packet", gpsio.PacketWarnAttrs(err, pkt, msgID)...)
	}
}
