//go:build linux

// Package ptpcmd implements the ptp subcommand of satpulsetool, which checks
// that packet hardware timestamping works on a network interface, using PTP
// messages.
package ptpcmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"time"

	"github.com/jclark/satpulse/gps/app/cmd"
	"github.com/jclark/satpulse/gps/ptime"
	"github.com/spf13/pflag"
)

type mode int

const (
	modeDescribe mode = iota
	modeListen
	modeSync
)

type flagVars struct {
	mode         mode
	iface        string
	hwtstamp     bool
	minorVersion int // -1 for both
	timeout      time.Duration
	jsonl        bool
}

const summary = `[-h|--help] [-l|--listen] [--hwtstamp] [-s|--sync]
            [--ptp-minor-version 0|1] [-t|--timeout seconds] [-j|--jsonl]
            interface`

// Cmd executes the ptp subcommand with the given arguments.
func Cmd(logWriter io.Writer, logLevel slog.Level, progName, cmdName string, args []string) (usage string, err error) {
	v, help, usageFunc, err := parseFlags(cmdName, args)
	if err != nil {
		return usageFunc(progName), err
	}
	if help {
		return usageFunc(progName), nil
	}
	lg := cmd.NewDefaultLogger(logWriter, logLevel)
	out := printer{w: os.Stdout, jsonl: v.jsonl}
	if v.mode == modeDescribe {
		return "", describe(v.iface, out)
	}
	ctx, cancel := cmd.CancelOnSignal(context.Background(), lg)
	defer cancel()
	if v.timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, v.timeout)
		defer cancel()
	}
	if v.mode == modeListen {
		return "", listen(ctx, v, out)
	}
	return "", syncTest(ctx, lg, v, out)
}

func parseFlags(cmdName string, args []string) (v flagVars, help bool, usageFunc func(string) string, err error) {
	flags := pflag.NewFlagSet(cmdName, pflag.ContinueOnError)
	flags.SortFlags = false
	var listen, sync bool
	var minorVersion uint
	var timeoutSec float64
	flags.BoolVarP(&help, "help", "h", false, "show usage help for the ptp command")
	flags.BoolVarP(&listen, "listen", "l", false, "show the PTP messages received")
	flags.BoolVar(&v.hwtstamp, "hwtstamp", false, "enable hardware timestamping before listening")
	flags.BoolVarP(&sync, "sync", "s", false, "send test Syncs and show their TX timestamps")
	flags.UintVar(&minorVersion, "ptp-minor-version", 0, "send only Syncs of PTP minor `version` 0 or 1, not both")
	flags.Float64VarP(&timeoutSec, "timeout", "t", 10, "stop after `seconds` (0 = until interrupted)")
	flags.BoolVarP(&v.jsonl, "jsonl", "j", false, "write output in JSON Lines format")
	usageFunc = cmd.UsageFunc(cmdName, summary, flags)
	if err = flags.Parse(args); err != nil || help {
		return
	}
	if flags.NArg() != 1 {
		err = fmt.Errorf("ptp command requires exactly one argument, the interface")
		return
	}
	v.iface = flags.Arg(0)
	if listen && sync {
		err = fmt.Errorf("--listen and --sync cannot be used together")
		return
	}
	if listen {
		v.mode = modeListen
	} else if sync {
		v.mode = modeSync
	}
	if v.hwtstamp && !listen {
		err = fmt.Errorf("--hwtstamp requires --listen")
		return
	}
	if flags.Changed("ptp-minor-version") && !sync {
		err = fmt.Errorf("--ptp-minor-version requires --sync")
		return
	}
	if minorVersion > 1 {
		err = fmt.Errorf("--ptp-minor-version must be 0 or 1")
		return
	}
	v.minorVersion = int(minorVersion)
	if !flags.Changed("ptp-minor-version") {
		v.minorVersion = -1
	}
	if flags.Changed("timeout") && v.mode == modeDescribe {
		err = fmt.Errorf("--timeout requires --listen or --sync")
		return
	}
	if math.IsNaN(timeoutSec) || math.IsInf(timeoutSec, 0) {
		err = fmt.Errorf("--timeout must be finite")
		return
	}
	if timeoutSec < 0 {
		err = fmt.Errorf("--timeout must not be negative")
		return
	}
	if timeoutSec >= float64(math.MaxInt64)/float64(time.Second) {
		err = fmt.Errorf("--timeout is too large")
		return
	}
	if timeoutSec > 0 && ptime.Seconds(timeoutSec) == 0 {
		err = fmt.Errorf("--timeout is too small")
		return
	}
	v.timeout = ptime.Seconds(timeoutSec)
	return
}

// printer writes each output object as a JSON line or as its String.
type printer struct {
	w     io.Writer
	jsonl bool
}

func (p printer) print(v fmt.Stringer) error {
	if p.jsonl {
		return json.NewEncoder(p.w).Encode(v)
	}
	_, err := fmt.Fprintln(p.w, v.String())
	return err
}

// noDataError reports that nothing was received, with exit code 2 as for
// the serial and sdp commands.
type noDataError struct {
	msg string
}

func (e noDataError) Error() string { return e.msg }
func (e noDataError) ExitCode() int { return 2 }
