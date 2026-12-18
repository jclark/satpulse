package lab

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
	"github.com/jclark/satpulse/time/lib/fuser"
	"github.com/jclark/satpulse/time/phc"
)

const (
	sysOffsetSamples = 6
	phcPollTimeout   = 100 * time.Millisecond
	freqCheckPeriod  = time.Second
	phcEventBufSize  = 64
)

type resolvedChan struct {
	cfgIndex int
	name     string
	index    uint32
	pin      uint32
	hasPin   bool
	edges    int
	subnano  bool
}

type phcHandle struct {
	clk        *phc.Clock
	device     string
	iface      string
	driver     string
	initFreq   float64
	chans      []resolvedChan
	byIndex    map[uint32]*resolvedChan
	enabledIdx []uint32
}

type rawPulse struct {
	ch        *resolvedChan
	timestamp ptime.SubnanoTime
	tRead     time.Time
	pair      *clockPair
}

type freqChange struct {
	prev float64
	cur  float64
}

type phcEvent struct {
	pulse      *rawPulse
	freqChange *freqChange
}

func openPHC(lg *slog.Logger, cfg *Config) (*phcHandle, error) {
	var path, iface, driver string
	if cfg.PHC.Device != "" {
		path = cfg.PHC.Device
	} else {
		iface = cfg.PHC.Interface
		idx, err := phc.IfPHCIndex(iface)
		if err != nil {
			return nil, err
		}
		if idx < 0 {
			return nil, configErrorf("interface %s does not have a PTP hardware clock", iface)
		}
		if d, err := phc.IfDriverName(iface); err == nil {
			driver = d
		}
		if netIf, err := net.InterfaceByName(iface); err == nil && netIf.Flags&net.FlagUp == 0 {
			lg.Warn("interface is down: PTP hardware clock external timestamps may not work", "interface", iface)
		}
		path = phc.ClockPath(idx)
	}
	clk, err := phc.Open(path)
	if err != nil {
		return nil, err
	}
	h := &phcHandle{
		clk:     clk,
		device:  path,
		iface:   iface,
		driver:  driver,
		byIndex: make(map[uint32]*resolvedChan, len(cfg.Channel)),
	}
	if err := h.resolveChannels(cfg.Channel); err != nil {
		clk.Close()
		return nil, err
	}
	freq, err := clk.FreqOffset()
	if err != nil {
		clk.Close()
		return nil, fmt.Errorf("failed to read PHC frequency offset: %w", err)
	}
	h.initFreq = freq
	return h, nil
}

func (h *phcHandle) resolveChannels(cfgs []ChannelConfig) error {
	nExtts := h.clk.ExttsChanCount()
	if nExtts == 0 {
		return configErrorf("PTP clock %s does not support external timestamping", h.device)
	}
	hasPins := h.clk.HasPins()
	nPins := h.clk.PinCount()
	usedPins := make(map[uint32]string)
	h.chans = make([]resolvedChan, len(cfgs))
	for i := range cfgs {
		cc := &cfgs[i]
		rc := resolvedChan{
			cfgIndex: i,
			name:     cc.Name,
		}
		if !hasPins {
			if cc.PHC.Pin != nil {
				return configErrorf("channel %q: PTP clock %s has no pins; phc.pin must not be specified", cc.Name, h.device)
			}
			rc.index = *cc.PHC.Index
		} else {
			rc.hasPin = true
			if cc.PHC.Pin != nil && cc.PHC.Index != nil {
				rc.pin = *cc.PHC.Pin
				rc.index = *cc.PHC.Index
			} else if cc.PHC.Pin != nil {
				rc.pin = *cc.PHC.Pin
				rc.index = rc.pin
			} else {
				rc.index = *cc.PHC.Index
				rc.pin = rc.index
			}
			if rc.pin >= uint32(nPins) {
				return configErrorf("channel %q: pin index %d out of range for PTP clock %s (max %d)", cc.Name, rc.pin, h.device, nPins-1)
			}
			if other, dup := usedPins[rc.pin]; dup {
				return configErrorf("channel %q: pin %d already used by channel %q", cc.Name, rc.pin, other)
			}
			usedPins[rc.pin] = cc.Name
		}
		if rc.index >= uint32(nExtts) {
			return configErrorf("channel %q: channel index %d out of range for PTP clock %s (max %d)", cc.Name, rc.index, h.device, nExtts-1)
		}
		if other, dup := h.byIndex[rc.index]; dup {
			return configErrorf("channel %q: phc.index %d already used by channel %q", cc.Name, rc.index, other.name)
		}
		h.chans[i] = rc
		h.byIndex[rc.index] = &h.chans[i]
	}
	return nil
}

// Only an explicit request warrants a warning on fallback.
func subnanoPolicy(setting *bool, clockName string) (request, warn bool) {
	if setting != nil {
		return *setting, *setting
	}
	return clockName == "jclark MCTC", false
}

func (h *phcHandle) enable(lg *slog.Logger, subnano *bool) error {
	var name string
	if subnano == nil {
		name, _ = h.clk.ClockName()
	}
	requestSubnano, warn := subnanoPolicy(subnano, name)
	indices := make([]uint32, len(h.chans))
	for i := range h.chans {
		indices[i] = h.chans[i].index
	}
	if err := h.clk.ExttsMask(indices); err != nil {
		return err
	}
	for i := range h.chans {
		ch := &h.chans[i]
		if ch.hasPin {
			if err := h.clk.PinSetFunc(ch.pin, phc.PinFuncExtts, ch.index); err != nil {
				return fmt.Errorf("channel %q: failed to configure pin %d: %w", ch.name, ch.pin, err)
			}
		}
		var err error
		if requestSubnano {
			ch.edges, ch.subnano, err = h.clk.ExttsEnableSubnano(ch.index)
		} else {
			ch.edges, err = h.clk.ExttsEnable(ch.index, true)
		}
		if err != nil {
			return fmt.Errorf("channel %q: failed to enable external timestamping on index %d: %w", ch.name, ch.index, err)
		}
		if warn && !ch.subnano {
			lg.Warn("fractional timestamps unavailable, using whole nanoseconds", "channel", ch.name)
		}
		h.enabledIdx = append(h.enabledIdx, ch.index)
		attrs := []any{"channel", ch.name, "index", ch.index, "edgesPerPulse", ch.edges, "subnano", ch.subnano}
		if ch.hasPin {
			attrs = append(attrs, "pin", ch.pin)
		}
		lg.Info("enabled PHC external timestamp channel", attrs...)
	}
	return nil
}

// startReader launches the PHC reader goroutine, which isolates hardware
// timestamp reading and SysOffset sampling from disk and network I/O.
func (h *phcHandle) startReader(ctx context.Context, lg *slog.Logger, wg *sync.WaitGroup) <-chan phcEvent {
	ch := make(chan phcEvent, phcEventBufSize)
	wg.Go(func() {
		defer close(ch)
		h.readWorker(ctx, lg, ch)
	})
	return ch
}

func (h *phcHandle) readWorker(ctx context.Context, lg *slog.Logger, evCh chan<- phcEvent) {
	lastFreq := h.initFreq
	lastFreqCheck := time.Now()
	send := func(ev phcEvent) bool {
		select {
		case evCh <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}
	checkFreq := func(now time.Time) bool {
		if now.Sub(lastFreqCheck) < freqCheckPeriod {
			return true
		}
		lastFreqCheck = now
		freq, err := h.clk.FreqOffset()
		if err != nil {
			lg.Warn("failed to read PHC frequency offset", "err", err)
			return true
		}
		if freq != lastFreq {
			prev := lastFreq
			lastFreq = freq
			return send(phcEvent{freqChange: &freqChange{prev: prev, cur: freq}})
		}
		return true
	}
	// Events queued before capture started are stale: discard events until a
	// poll finds none pending, as satpulsed does.
	stale := true
	for {
		if ctx.Err() != nil {
			return
		}
		if !h.clk.ExttsAvailable(phcPollTimeout) {
			stale = false
			if !checkFreq(time.Now()) {
				return
			}
			continue
		}
		ts, idx, err := h.clk.ReadExttsSubnano()
		tRead := time.Now().UTC()
		if err != nil {
			if !errors.Is(err, syscall.EAGAIN) {
				lg.Warn("error reading PHC external timestamp", "err", err)
			}
			continue
		}
		ch, ok := h.byIndex[idx]
		if !ok || stale {
			continue
		}
		// The fractional word is reserved unless this channel negotiated it.
		if !ch.subnano {
			ts.NanoFrac = 0
		}
		var pair *clockPair
		ms, err := h.clk.SysOffset(sysOffsetSamples)
		if err != nil {
			lg.Warn("error reading PHC/system clock offset", "err", err)
		} else {
			p, s, prec := ms.Reduce()
			pair = &clockPair{phc: p, sys: s, precision: prec}
		}
		if !send(phcEvent{pulse: &rawPulse{
			ch:        ch,
			timestamp: ts,
			tRead:     tRead,
			pair:      pair,
		}}) {
			return
		}
		if !checkFreq(tRead) {
			return
		}
	}
}

// close disables enabled channels only when no other process has the PHC device open,
// then closes the device descriptor.
func (h *phcHandle) close(lg *slog.Logger) {
	if len(h.enabledIdx) > 0 {
		h.maybeDisableChannels(lg)
	}
	if err := h.clk.Close(); err != nil {
		lg.Warn("error closing PHC", "path", h.device, "err", err)
	}
}

func (h *phcHandle) maybeDisableChannels(lg *slog.Logger) {
	realPath, err := filepath.EvalSymlinks(h.device)
	if err != nil {
		lg.Warn("could not resolve PHC path; leaving channels enabled", "path", h.device, "err", err)
		return
	}
	pids, err := fuser.ListPIDs(realPath)
	if err != nil {
		lg.Warn("could not inspect processes using PHC; leaving channels enabled", "path", realPath, "err", err)
		return
	}
	self := os.Getpid()
	var others []int
	for _, pid := range pids {
		if pid != self {
			others = append(others, pid)
		}
	}
	if len(others) > 0 {
		lg.Info("other processes have PHC open; leaving channels enabled", "path", realPath, "pids", others)
		return
	}
	for _, idx := range h.enabledIdx {
		if _, err := h.clk.ExttsEnable(idx, false); err != nil {
			lg.Warn("error disabling PHC external timestamp channel", "path", h.device, "index", idx, "err", err)
		}
	}
	lg.Debug("disabled PHC external timestamp channels", "path", h.device, "indices", h.enabledIdx)
}
