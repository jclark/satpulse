package lab

import (
	"context"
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

	temps, err := newTempSampler(cfg.Temp)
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

	if err := phcH.enable(lg); err != nil {
		return err
	}

	instance := cfg.instanceName(configPath)
	rf, err := openRunFiles(cfg.Log.Dir, instance)
	if err != nil {
		return err
	}
	defer func() {
		if err := rf.close(); err != nil {
			lg.Error("error closing run files", "err", err)
		}
	}()

	ver, _ := cmd.Version()
	startTime := time.Now().UTC()
	meta := buildMetadata(ver, startTime, instance, rf.run, cfg, phcH, recvs)
	if err := rf.writeMeta(meta); err != nil {
		return fmt.Errorf("write metadata file %s: %w", rf.metaPath, err)
	}
	lg.Info("started experiment run", "instance", instance, "run", rf.run, "stream", rf.streamPath, "meta", rf.metaPath)

	hub := newStreamHub(cfg.HTTP.historyCap())
	status := newRunStatus(meta, rf.streamPath, rf.metaPath, ntpState, temps, hub)

	runCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		hub.close()
		wg.Wait()
	}()

	if cfg.HTTP.Listen != "" {
		if _, err := startHTTP(runCtx, lg, &wg, cfg.HTTP, meta, status, hub); err != nil {
			return err
		}
	}

	onWarn := status.addWarning
	temps.start(runCtx, lg, &wg, onWarn)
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
	for ev := range evCh {
		if ev.pulse != nil {
			handlePulse(lg, cfg.PHC.Temp, *ev.pulse, tracker, recvs, temps, rf, hub, status, onWarn)
		}
		if fc := ev.freqChange; fc != nil {
			msg := fmt.Sprintf("PHC frequency adjustment changed from %.3f ppb to %.3f ppb", fc.prev, fc.cur)
			lg.Warn(msg, "prevPPB", fc.prev, "curPPB", fc.cur)
			status.recordFreqChange(fc.cur)
			onWarn(msg)
		}
	}
	return nil
}

func buildMetadata(ver string, start time.Time, instance string, runNum int, cfg *Config, phcH *phcHandle, recvs []*chanReceiver) *Metadata {
	chans := make([]ChanMetadata, len(phcH.chans))
	for i := range phcH.chans {
		rc := &phcH.chans[i]
		cc := &cfg.Channel[rc.cfgIndex]
		ci := ChanMetadata{
			Name:       rc.name,
			PHCIndex:   rc.index,
			Edges:      rc.edges,
			Oscillator: cc.Oscillator,
			Temp:       rc.temp,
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
	var tempMeta []TempMetadata
	if len(cfg.Temp) > 0 {
		tempMeta = make([]TempMetadata, len(cfg.Temp))
		for i, t := range cfg.Temp {
			tempMeta[i] = TempMetadata{Name: t.Name, Path: t.Path}
		}
	}
	return &Metadata{
		Version:   ver,
		StartTime: start,
		Instance:  instance,
		Run:       runNum,
		PHC: PHCMetadata{
			Device:     phcH.device,
			Interface:  phcH.iface,
			Driver:     phcH.driver,
			ExttsChans: phcH.clk.ExttsChanCount(),
			Pins:       phcH.clk.PinCount(),
			FreqOffset: phcH.initFreq,
			Temp:       cfg.PHC.Temp,
		},
		Channels: chans,
		Temp:     tempMeta,
	}
}

func handlePulse(
	lg *slog.Logger,
	phcTemp string,
	p rawPulse,
	tracker *pulseTracker,
	recvs []*chanReceiver,
	temps *tempSampler,
	rf *runFiles,
	hub *streamHub,
	status *runStatus,
	onWarn func(string),
) {
	rec := Record{
		Chan:      p.ch.name,
		Timestamp: p.timestamp,
		TRead:     p.tRead,
		Temp:      temps.reading(p.ch.temp, p.tRead),
		RefTemp:   temps.reading(phcTemp, p.tRead),
	}
	var prec time.Duration
	recv := recvs[p.ch.cfgIndex]
	if p.pair != nil {
		prec = p.pair.precision
		tPulse, step, stepped := tracker.update(p.timestamp, *p.pair)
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
	line, err := marshalRecord(rec)
	if err != nil {
		lg.Error("failed to marshal pulse record", "err", err)
		return
	}
	if err := rf.writeLine(line); err != nil {
		lg.Error("failed to write pulse record", "path", rf.streamPath, "err", err)
	}
	hub.publish(line)
	status.recordPulse(rec, recv != nil, prec, tracker.hasScale, tracker.scale)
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
