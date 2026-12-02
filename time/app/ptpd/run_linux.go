//go:build linux

package ptpd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/jclark/satpulse/gps/app/cmd"
	"github.com/jclark/satpulse/time/lib/ifwait"
	"github.com/jclark/satpulse/time/lib/sockts"
	"github.com/jclark/satpulse/time/phc"
	"github.com/spf13/pflag"
)

const (
	configFileEnvVar  = "SATPULSE_CONFIG_FILE"
	defaultConfigPath = "/etc/satpulse.toml"

	ptpEventPort   = 319
	ptpGeneralPort = 320

	existTimeout     = 30 * time.Second
	logWaitTimeout   = time.Second / 2
	netRetryInterval = 5 * time.Second

	// Exit codes based on BSD sysexits.h (matching satpulsed).
	exitSuccess = 0
	exitFailure = 1
	exitUsage   = 64
	exitNoPerm  = 77
	exitConfig  = 78
)

var ptpMulticastAddr = netip.AddrFrom4([4]byte{224, 0, 1, 129})

type flagVars struct {
	verbose     bool
	wait        bool
	configFiles []string
}

const flagSummary = `[-h|--help] [-V|--version] [-v|--verbose] [-w|--wait] [-f|--config-file path]`

func parseFlags(cmdName string, args []string) (*flagVars, string, error) {
	help := false
	showVersion := false
	vars := flagVars{}

	flags := pflag.NewFlagSet(cmdName, pflag.ContinueOnError)
	flags.BoolVarP(&help, "help", "h", false, "show help")
	flags.BoolVarP(&vars.verbose, "verbose", "v", false, "log more information")
	flags.BoolVarP(&vars.wait, "wait", "w", false, "wait for the network interface to be ready")
	flags.BoolVarP(&showVersion, "version", "V", false, "show version information")
	flags.StringSliceVarP(&vars.configFiles, "config-file", "f", nil, "configuration file")
	usage := func() string {
		return fmt.Sprintf("Usage: %s %s\nOptions:\n%s", cmdName, flagSummary, flags.FlagUsages())
	}
	if err := flags.Parse(args); err != nil {
		return nil, usage(), err
	}
	if help {
		return nil, usage(), nil
	}
	if showVersion {
		return nil, cmd.VersionInfo() + "\n", nil
	}
	if flags.NArg() != 0 {
		return nil, usage(), fmt.Errorf("%s command must not have non-option arguments", cmdName)
	}
	if len(vars.configFiles) == 0 {
		if f := os.Getenv(configFileEnvVar); f != "" {
			vars.configFiles = []string{f}
		} else {
			vars.configFiles = []string{defaultConfigPath}
		}
	}
	return &vars, "", nil
}

func exitCode(err error) int {
	if err == nil {
		return exitSuccess
	}
	var cfgErr *ConfigError
	if errors.As(err, &cfgErr) {
		return exitConfig
	}
	if errors.Is(err, os.ErrPermission) {
		return exitNoPerm
	}
	return exitFailure
}

// Cmd is the main entry point for satpulseptpd.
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
	cfg, configPath, err := LoadFileConfig(vars.configFiles...)
	if err != nil {
		cmd.ErrPrintlnWithDetail(progName, err)
		os.Exit(exitConfig)
	}
	if vars.wait {
		cfg.Wait = true
	}
	level := slog.LevelInfo
	if vars.verbose || cfg.Verbose {
		level = slog.LevelDebug
	}
	lg := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(lg)

	ver, buildDate := cmd.Version()
	lg.Info("starting satpulseptpd", "version", ver, "buildDate", buildDate, "configPath", configPath)

	ctx, _ := cmd.CancelOnSignal(context.Background(), lg)
	if err := run(ctx, lg, cfg); err != nil {
		cmd.ErrPrintln(progName, err)
		os.Exit(exitCode(err))
	}
}

func run(ctx context.Context, lg *slog.Logger, cfg *FileConfig) error {
	if err := cfg.validate(); err != nil {
		return err
	}
	w, err := ifwait.NewIfWaiter(cfg.Interface)
	if err != nil {
		return err
	}
	defer w.Close()
	if cfg.Wait {
		if err := waitIfaceCond(ctx, lg, w, nil, "does not exist", existTimeout); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
	iface, err := net.InterfaceByName(cfg.Interface)
	if err != nil {
		return fmt.Errorf("interface %s: %w", cfg.Interface, err)
	}
	driverFlags, err := phc.IfDriverFlags(cfg.Interface)
	if err != nil {
		lg.Warn("could not query interface driver flags; using generic defaults", "interface", cfg.Interface, "err", err)
	}
	resolved, err := cfg.Resolve(driverFlags, iface.HardwareAddr)
	if err != nil {
		return err
	}
	lg.Info("resolved PTP server configuration",
		"interface", resolved.Interface,
		"clockIdentity", resolved.ClockIdentity.String(),
		"domainNumber", resolved.DomainNumber,
		"majorSdoId", resolved.MajorSdoID,
		"minorSdoId", resolved.MinorSdoID,
		"ptpMinorVersion", resolved.PTPMinorVersion,
		"ptpMinorVersionReason", resolved.PTPMinorVersionReason,
		"txTimestampTimeout", resolved.TxTimestampTimeout.String(),
		"txTimestampTimeoutReason", resolved.TxTimeoutReason,
		"syncInterval", resolved.SyncInterval.String(),
		"announceInterval", resolved.AnnounceInterval.String(),
		"ingressLatency", resolved.IngressLatency.Nanoseconds(),
		"egressLatency", resolved.EgressLatency.Nanoseconds(),
		"udsAddress", resolved.UDSAddress)
	mgmt, err := listenMgmtUDS(resolved.UDSAddress)
	if err != nil {
		return err
	}
	defer os.Remove(resolved.UDSAddress)
	srv := NewServer(*resolved, lg)
	// satpulsed updates the settings while there is no carrier, so the
	// management socket is served for the whole run.
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	wg.Go(func() { srv.RunMgmt(ctx, mgmt) })
	if err := serveNet(ctx, lg, srv, w); err != nil {
		return err
	}
	lg.Info("satpulseptpd stopped")
	return nil
}

// serveNet serves PTP on the network whenever the interface has carrier,
// until ctx is canceled. Hardware timestamping and the sockets are set up
// afresh each time carrier returns, since the PHY may not keep its
// timestamping state without carrier. An error setting them up is returned
// the first time and retried after that.
func serveNet(ctx context.Context, lg *slog.Logger, srv *Server, w *ifwait.IfWaiter) error {
	ifname := w.Name()
	for first := true; ; first = false {
		if err := waitIfaceCond(ctx, lg, w, hasCarrier, "has no carrier", 0); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		rx, tx, gen, err := openNet(ifname)
		if err != nil {
			if first {
				return err
			}
			lg.Error("cannot serve PTP on the network; retrying", "interface", ifname, "err", err)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(netRetryInterval):
				continue
			}
		}
		if !first {
			lg.Info("serving PTP again", "interface", ifname)
		}
		netCtx, cancel := context.WithCancel(ctx)
		lost := w.SetCond(noCarrier)
		var lostWG sync.WaitGroup
		lostWG.Go(func() {
			select {
			case _, ok := <-lost:
				if !ok {
					lg.Warn("netlink error watching for loss of carrier", "interface", ifname, "err", w.Err())
					return
				}
				lg.Info("carrier lost; stopped serving PTP until it returns", "interface", ifname)
				cancel()
			case <-netCtx.Done():
			}
		})
		srv.RunNet(netCtx, rx, tx, gen)
		cancel()
		lostWG.Wait()
		if ctx.Err() != nil {
			return nil
		}
	}
}

func hasCarrier(flags net.Flags) bool {
	return flags&net.FlagRunning != 0
}

func noCarrier(flags net.Flags) bool {
	return flags&net.FlagRunning == 0
}

// openNet enables hardware timestamping on ifname and opens the sockets
// that serve PTP on it.
func openNet(ifname string) (*sockts.RxConn, *sockts.TxConn, *net.UDPConn, error) {
	if err := sockts.EnableHW(ifname, sockts.RxFilterPTPv2Event, sockts.RxFilterPTPv2L4Event); err != nil {
		return nil, nil, nil, fmt.Errorf("enabling hardware timestamping on %s: %w", ifname, err)
	}
	rx, err := sockts.ListenRx(ifname, ptpMulticastAddr, ptpEventPort)
	if err != nil {
		return nil, nil, nil, err
	}
	tx, err := sockts.DialTx(ifname, netip.AddrPortFrom(ptpMulticastAddr, ptpEventPort))
	if err != nil {
		rx.Close()
		return nil, nil, nil, err
	}
	gen, err := sockts.DialMulticast(ifname, ptpGeneralPort, netip.AddrPortFrom(ptpMulticastAddr, ptpGeneralPort))
	if err != nil {
		rx.Close()
		tx.Close()
		return nil, nil, nil, err
	}
	return rx, tx, gen, nil
}

func waitIfaceCond(ctx context.Context, lg *slog.Logger, w *ifwait.IfWaiter, f func(net.Flags) bool, status string, timeout time.Duration) error {
	var timeoutTimer <-chan time.Time
	if timeout != 0 {
		timeoutTimer = time.After(timeout)
	}
	start := time.Now()
	logTimer := time.After(logWaitTimeout)
	ch := w.SetCond(f)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return w.Err()
			}
			if logTimer == nil {
				lg.Info("waited for interface", "name", w.Name(), "t", time.Since(start).String())
			}
			return nil
		case <-logTimer:
			lg.Info("interface not ready; waiting", "name", w.Name(), "status", status)
			logTimer = nil
		case <-timeoutTimer:
			return fmt.Errorf("interface %s %s: waited for %s: giving up", w.Name(), status, timeout)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func listenMgmtUDS(path string) (*net.UnixConn, error) {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&(os.ModeSocket|os.ModeSymlink) == 0 {
			return nil, fmt.Errorf("management socket path %s exists and is not a socket", path)
		}
		if err := probeStaleUnixgram(path); err != nil {
			return nil, err
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("removing stale management socket %s: %w", path, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		return nil, fmt.Errorf("listening on management socket %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o660); err != nil {
		conn.Close()
		os.Remove(path)
		return nil, fmt.Errorf("chmod %s: %w", path, err)
	}
	return conn, nil
}

// probeStaleUnixgram returns nil if path is a stale unixgram socket
// (ECONNREFUSED), or an error if another process is actively listening on it.
func probeStaleUnixgram(path string) error {
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: path, Net: "unixgram"})
	if err == nil {
		conn.Close()
		return fmt.Errorf("management socket %s is already in use", path)
	}
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT) {
		return nil
	}
	return fmt.Errorf("probing management socket %s: %w", path, err)
}
