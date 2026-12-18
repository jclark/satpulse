package lab

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/jclark/satpulse/gps/app/cmd"
	"github.com/jclark/satpulse/gps/lib/ntptime"
)

const ntpCheckInterval = 10 * time.Second

// Cmd is the entry point for the satpulselab command.
func Cmd(progName string, args []string) {
	vars, msg, err := parseFlags(progName, args)
	if vars == nil {
		code := exitSuccess
		if err != nil {
			cmd.ErrPrintln(progName, err)
			code = exitUsage
		}
		fmt.Fprint(os.Stderr, msg)
		os.Exit(code)
	}
	cfg, configPath, err := LoadConfig(vars.configFiles...)
	if err != nil {
		cmd.ErrPrintlnWithDetail(progName, err)
		os.Exit(exitConfig)
	}
	level := slog.LevelInfo
	if vars.verbose || cfg.Log.Verbose {
		level = slog.LevelDebug
	}
	var handler slog.Handler
	if vars.sdLog {
		handler = newSdHandler(level, os.Stdout)
	} else {
		handler = slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level})
	}
	lg := slog.New(handler)
	slog.SetDefault(lg)
	ver, buildDate := cmd.Version()
	lg.Info("starting satpulselab", "version", ver, "buildDate", buildDate, "configPath", configPath)

	ctx, _ := cmd.CancelOnSignal(context.Background(), lg)
	if err := run(ctx, lg, cfg, configPath); err != nil {
		cmd.ErrPrintln(progName, err)
		os.Exit(exitCode(err))
	}
}

func run(ctx context.Context, lg *slog.Logger, cfg *Config, configPath string) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	ntpState, err := ntptime.Get()
	if err != nil {
		return fmt.Errorf("cannot read system clock NTP state: %w", err)
	}
	if !ntpState.Synchronized {
		return errors.New("system clock is not synchronized")
	}

	sensors, err := newSensorSampler(cfg.Sensor)
	if err != nil {
		return err
	}

	phcH, err := openPHC(lg, cfg)
	if err != nil {
		return err
	}
	defer phcH.close(lg)

	recvs, err := openReceivers(ctx, lg, cfg.Channel)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	recvsStarted := false
	defer func() {
		if !recvsStarted {
			for _, r := range recvs {
				if r != nil {
					r.closeStartup()
				}
			}
		}
	}()

	if err := phcH.enable(lg, cfg.PHC.Subnano); err != nil {
		return err
	}

	instance := cfg.instanceName(configPath)
	startTime := time.Now().UTC()
	session := newSession(startTime)
	rf, err := openRunFiles(cfg.Log.Dir, instance, session)
	if err != nil {
		return err
	}
	defer func() {
		if err := rf.close(); err != nil {
			lg.Error("error closing run files", "err", err)
		}
	}()

	ver, _ := cmd.Version()
	meta := buildMetadata(ver, session, instance, cfg, phcH, recvs, sensors)
	metaLine, err := marshalRecord(meta)
	if err != nil {
		return err
	}
	// The metadata is a block of its own, so that it can be sent ahead of
	// whatever history an HTTP client gets.
	metaBlock := newBlock(metaLine, startTime)
	if err := rf.writeBlock(metaBlock); err != nil {
		return fmt.Errorf("write metadata to %s: %w", rf.streamPath, err)
	}
	lg.Info("started experiment run", "instance", instance, "session", meta.Session, "stream", rf.streamPath)

	store := newRecordStore(blockSize, cfg.HTTP.history())
	status := newRunStatus(meta, rf.streamPath, startTime, ntpState, sensors, store)

	runCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		store.close()
		wg.Wait()
	}()

	if cfg.HTTP.Listen != "" {
		if _, err := startHTTP(runCtx, lg, &wg, cfg.HTTP, meta, metaBlock, status, store); err != nil {
			return err
		}
	}

	onWarn := status.addWarning
	sensorCh := sensors.start(runCtx, lg, &wg, onWarn)
	for _, r := range recvs {
		if r != nil {
			r.start(runCtx, lg, &wg, status, onWarn)
		}
	}
	recvsStarted = true
	wg.Go(func() {
		monitorNTP(runCtx, lg, status, onWarn)
	})

	evCh := phcH.startReader(runCtx, lg, &wg)
	tracker := newPulseTracker()
	for {
		select {
		case ev, ok := <-evCh:
			if !ok {
				writeBlock(lg, store.finish(time.Now()), rf)
				return nil
			}
			if ev.pulse != nil {
				handlePulse(lg, *ev.pulse, tracker, recvs, rf, store, status, onWarn)
			}
			if fc := ev.freqChange; fc != nil {
				msg := fmt.Sprintf("PHC frequency adjustment changed from %.3f ppb to %.3f ppb", fc.prev, fc.cur)
				lg.Warn(msg, "prevPPB", fc.prev, "curPPB", fc.cur)
				status.recordFreqChange(fc.cur)
				onWarn(msg)
			}
		case rec := <-sensorCh:
			writeRecord(lg, rec, rf, store)
		}
	}
}

// newSession returns a UUID to identify a session that starts at time start.
// It is a version 7 UUID, which begins with the time in milliseconds, so that
// sessions sort by when they started; the rest is random.
func newSession(start time.Time) string {
	var b [16]byte
	rand.Read(b[:])
	ms := uint64(start.UnixMilli())
	b[0], b[1], b[2], b[3], b[4], b[5] = byte(ms>>40), byte(ms>>32), byte(ms>>24), byte(ms>>16), byte(ms>>8), byte(ms)
	b[6] = b[6]&0x0f | 0x70
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func buildMetadata(ver, session, instance string, cfg *Config, phcH *phcHandle, recvs []*chanReceiver, sensors *sensorSampler) *Metadata {
	chans := make([]ChanMetadata, len(phcH.chans))
	for i := range phcH.chans {
		rc := &phcH.chans[i]
		cc := &cfg.Channel[rc.cfgIndex]
		ci := ChanMetadata{
			Name:       rc.name,
			PHCIndex:   rc.index,
			Edges:      rc.edges,
			Subnano:    rc.subnano,
			Oscillator: cc.Oscillator,
			Sensor:     cc.Sensor,
		}
		if rc.hasPin {
			pin := rc.pin
			ci.PHCPin = &pin
		}
		if cc.Serial != nil {
			ci.Serial = cc.Serial.Device
		}
		if cc.TCP != nil {
			ci.TCP = cc.TCP.Address
		}
		if r := recvs[rc.cfgIndex]; r != nil {
			ci.Receiver = r.receiverInfo
			if r.configProps != nil && !r.configProps.IsEmpty() {
				ci.Config = r.configProps
			}
		}
		chans[i] = ci
	}
	return &Metadata{
		Session:  session,
		Version:  ver,
		Instance: instance,
		PHC: PHCMetadata{
			Device:     phcH.device,
			Interface:  phcH.iface,
			Driver:     phcH.driver,
			ExttsChans: phcH.clk.ExttsChanCount(),
			Pins:       phcH.clk.PinCount(),
			FreqOffset: phcH.initFreq,
			Sensor:     cfg.PHC.Sensor,
		},
		Channels: chans,
		Sensors:  sensors.metadata(),
	}
}

func handlePulse(
	lg *slog.Logger,
	p rawPulse,
	tracker *pulseTracker,
	recvs []*chanReceiver,
	rf *runFiles,
	store *recordStore,
	status *runStatus,
	onWarn func(string),
) {
	rec := Record{
		Chan:      p.ch.name,
		Timestamp: p.timestamp,
		TRead:     p.tRead,
	}
	var prec time.Duration
	recv := recvs[p.ch.cfgIndex]
	if p.pair != nil {
		prec = p.pair.precision
		tPulse, step, stepped := tracker.update(p.timestamp.Nano, *p.pair)
		rec.TPulse = &tPulse
		if stepped {
			msg := fmt.Sprintf("PHC step detected: %s", step)
			lg.Warn(msg, "step", step, "channel", p.ch.name, "timestamp", p.timestamp)
			status.recordStep()
			onWarn(msg)
		}
		if recv != nil {
			if q, ok := recv.qErr.match(tPulse); ok {
				rec.QErr = &q
			}
		}
	}
	writeRecord(lg, rec, rf, store)
	status.recordPulse(rec, recv != nil, prec, tracker.hasScale, tracker.scale)
}

// writeRecord adds a pulse or sensor record to the stream, which gives it to
// the HTTP clients, and writes the block to the file if that completes one.
func writeRecord(lg *slog.Logger, rec any, rf *runFiles, store *recordStore) {
	line, err := marshalRecord(rec)
	if err != nil {
		lg.Error("failed to marshal record", "err", err)
		return
	}
	writeBlock(lg, store.add(line, time.Now()), rf)
}

func writeBlock(lg *slog.Logger, b *block, rf *runFiles) {
	if b == nil {
		return
	}
	if err := rf.writeBlock(b); err != nil {
		lg.Error("failed to write records", "path", rf.streamPath, "err", err)
	}
}

func monitorNTP(ctx context.Context, lg *slog.Logger, status *runStatus, onWarn func(string)) {
	synced := true
	ticker := time.NewTicker(ntpCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			st, err := ntptime.Get()
			if err != nil {
				lg.Warn("failed to read system clock NTP state", "err", err)
				continue
			}
			status.setNTP(st)
			if synced && !st.Synchronized {
				msg := "system clock lost NTP synchronization"
				lg.Warn(msg)
				onWarn(msg)
				synced = false
			} else if !synced && st.Synchronized {
				lg.Info("system clock regained NTP synchronization")
				synced = true
			}
		}
	}
}
