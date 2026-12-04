//go:build linux

package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"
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

// runPTPServer runs PTP server mode until ctx is canceled: it serves PTP on
// the interface whenever it has carrier, and takes timing metadata from the
// GNSS end on the timing metadata socket throughout.
func runPTPServer(ctx context.Context, lg *slog.Logger, cfg *Config) error {
	ifname := cfg.PHC.Interface
	w, err := ifwait.NewIfWaiter(ifname)
	if err != nil {
		return err
	}
	defer w.Close()
	if cfg.PHC.Wait {
		if err := ts.WaitIface(ctx, lg, w, nil, "does not exist", ifaceExistTimeout); err != nil {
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
	// Wait for the interface to be up even without --wait, since serving
	// needs carrier anyway: until then a CM4 or CM5 MAC has not attached its
	// PHY, whose ID decides the driver flags.
	if err := ts.WaitIface(ctx, lg, w, func(flags net.Flags) bool { return flags&net.FlagUp != 0 }, "is down", 0); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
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
	socketPath := cfg.PTP.Server.SocketPath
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
		"socketPath", socketPath)
	md, err := ptpgm.ListenMetadata(socketPath)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	netCh := make(chan ptpgm.NetEvent)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	wg.Go(func() { ptpgm.InstanceWorker(ctx, ptp.NewInstance(*ic), md, netCh, settings.TxTimestampTimeout, lg) })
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
// timestamping on it. The sockets come first, so that the interface's
// timestamping configuration is not changed if they cannot be opened.
// Binding them does not detect another PTP server such as ptp4l, since
// they share ports 319 and 320 with SO_REUSEADDR.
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
