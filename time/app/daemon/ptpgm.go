//go:build linux

package daemon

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

	"github.com/jclark/satpulse/time/internal/ptpgm"
	"github.com/jclark/satpulse/time/internal/ts"
	"github.com/jclark/satpulse/time/internal/txts"
	"github.com/jclark/satpulse/time/lib/ifwait"
	"github.com/jclark/satpulse/time/lib/ptp"
	"github.com/jclark/satpulse/time/lib/sockts"
	"github.com/jclark/satpulse/time/phc"
)

const (
	ptpEventPort   = 319
	ptpGeneralPort = 320

	ifaceExistTimeout = 30 * time.Second
	netRetryInterval  = 5 * time.Second
)

var ptpMulticastAddr = netip.AddrFrom4([4]byte{224, 0, 1, 129})

// runPTPServer runs server mode until ctx is canceled: it serves PTP on the
// interface whenever it has carrier, and receives grandmaster settings from
// satpulsed on the management socket throughout.
func runPTPServer(ctx context.Context, lg *slog.Logger, cfg *Config) error {
	ifname := cfg.PHC.Interface
	w, err := ifwait.NewIfWaiter(ifname)
	if err != nil {
		return err
	}
	defer w.Close()
	if cfg.PHC.Wait {
		// Wait for the interface to be up, as ts.OpenClock does: until then
		// a CM4 or CM5 MAC has not attached its PHY, whose ID decides the
		// driver flags.
		err := ts.WaitIface(ctx, lg, w, nil, "does not exist", ifaceExistTimeout)
		if err == nil {
			err = ts.WaitIface(ctx, lg, w, func(flags net.Flags) bool { return flags&net.FlagUp != 0 }, "is down", 0)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
	iface, err := net.InterfaceByName(ifname)
	if err != nil {
		return fmt.Errorf("interface %s: %w", ifname, err)
	}
	driverFlags, err := phc.IfDriverFlags(ifname)
	if err != nil {
		lg.Warn("could not query interface driver flags; using generic defaults", "interface", ifname, "err", err)
	}
	settings, err := cfg.ptpServerSettings(driverFlags, iface.HardwareAddr)
	if err != nil {
		return err
	}
	ic := &settings.Instance
	uds := cfg.PTP.Server.UDSAddress
	lg.Info("PTP server configuration",
		"interface", ifname,
		"clockIdentity", ic.ClockIdentity.String(),
		"domainNumber", ic.DomainNumber,
		"majorSdoId", ic.MajorSdoID,
		"minorSdoId", ic.MinorSdoID,
		"ptpMinorVersion", ic.PTPMinorVersion,
		"ptpMinorVersionReason", settings.PTPMinorVersionReason,
		"txTimestampTimeout", settings.TxTimestampTimeout.String(),
		"txTimestampTimeoutReason", settings.TxTimestampTimeoutReason,
		"syncInterval", ptp.LogIntervalDuration(ic.LogSyncInterval).String(),
		"announceInterval", ptp.LogIntervalDuration(ic.LogAnnounceInterval).String(),
		"ingressLatency", ic.IngressLatency.Nanoseconds(),
		"egressLatency", ic.EgressLatency.Nanoseconds(),
		"initialListen", ic.InitialListen,
		"announceReceiptTimeout", ic.AnnounceReceiptTimeout,
		"udsAddress", uds)
	mgmt, err := listenMgmtUDS(uds)
	if err != nil {
		return err
	}
	defer os.Remove(uds)
	ctx, cancel := context.WithCancel(ctx)
	netCh := make(chan ptpgm.NetEvent)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	wg.Go(func() { ptpgm.InstanceWorker(ctx, ptp.NewInstance(*ic), mgmt, netCh, settings.TxTimestampTimeout, lg) })
	if err := serveNet(ctx, lg, w, netCh); err != nil {
		return err
	}
	lg.Info("PTP server stopped")
	return nil
}

// serveNet tells the worker that the network is up whenever the interface
// has carrier, until ctx is canceled. Hardware timestamping and the sockets
// are set up afresh each time carrier returns, since the PHY may not keep
// its timestamping state without carrier. An error setting them up is
// returned the first time and retried after that.
func serveNet(ctx context.Context, lg *slog.Logger, w *ifwait.IfWaiter, netCh chan<- ptpgm.NetEvent) error {
	ifname := w.Name()
	for first := true; ; first = false {
		if err := ts.WaitIface(ctx, lg, w, hasCarrier, "has no carrier", 0); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		// Watch for loss of carrier from now, so that a flap while the
		// sockets and hardware timestamping are being set up is not missed.
		lost := w.SetCond(noCarrier)
		n, err := openNet(ifname)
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
		select {
		case netCh <- ptpgm.NetEvent{Net: n}:
		case <-ctx.Done():
			closeNet(n)
			return nil
		}
		if !first {
			lg.Info("serving PTP again", "interface", ifname)
		}
		select {
		case _, ok := <-lost:
			if !ok {
				return fmt.Errorf("watching interface %s for loss of carrier: %w", ifname, w.Err())
			}
		case <-ctx.Done():
			return nil
		}
		lg.Info("carrier lost; stopped serving PTP until it returns", "interface", ifname)
		closed := make(chan struct{})
		select {
		case netCh <- ptpgm.NetEvent{Done: closed}:
		case <-ctx.Done():
			return nil
		}
		select {
		case <-closed:
		case <-ctx.Done():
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

// openNet opens the sockets that serve PTP on ifname and enables hardware
// timestamping on it. The sockets come first: binding ports 319 and 320
// fails if another PTP server such as ptp4l has them, and that must be
// found before changing the interface's timestamping configuration, which
// the other server relies on.
func openNet(ifname string) (*ptpgm.Net, error) {
	rx, err := sockts.ListenRx(ifname, ptpMulticastAddr, ptpEventPort)
	if err != nil {
		return nil, err
	}
	tx, err := sockts.DialTx(ifname, netip.AddrPortFrom(ptpMulticastAddr, ptpEventPort))
	if err != nil {
		rx.Close()
		return nil, err
	}
	gen, err := sockts.DialMulticast(ifname, ptpGeneralPort, netip.AddrPortFrom(ptpMulticastAddr, ptpGeneralPort))
	if err != nil {
		rx.Close()
		tx.Close()
		return nil, err
	}
	reopenTx := func() (txts.Conn, error) {
		tx, err := sockts.DialTx(ifname, netip.AddrPortFrom(ptpMulticastAddr, ptpEventPort))
		if err != nil {
			return nil, err
		}
		return tx, nil
	}
	n := &ptpgm.Net{Rx: rx, Tx: tx, ReopenTx: reopenTx, Gen: gen}
	if err := sockts.EnableHW(ifname, sockts.RxFilterPTPv2Event, sockts.RxFilterPTPv2L4Event); err != nil {
		closeNet(n)
		return nil, fmt.Errorf("enabling hardware timestamping on %s: %w", ifname, err)
	}
	return n, nil
}

func closeNet(n *ptpgm.Net) {
	_ = n.Rx.Close()
	_ = n.Tx.Close()
	_ = n.Gen.Close()
}

// listenMgmtUDS listens on the management socket at path, first removing a
// stale socket left there. The path may also be a dangling symlink: ptp4l,
// when its uds_address is /var/run/ptp/ptp4l, creates /var/run/ptp4l as a
// symlink to it and leaves the symlink when it stops.
func listenMgmtUDS(path string) (*net.UnixConn, error) {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			if target, err := os.Stat(path); err == nil {
				fi = target
			}
		}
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
// (ECONNREFUSED) or a dangling symlink (ENOENT), or an error if another
// process is actively listening on it.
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
