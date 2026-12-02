//go:build linux

package sockts

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"syscall"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
	"golang.org/x/sys/unix"
)

var (
	// ErrTimestampTimeout is returned when a TX hardware timestamp does not
	// arrive within the requested timeout.
	ErrTimestampTimeout = errors.New("TX hardware timestamp timed out")

	// ErrNoTimestamp is returned when a packet or error-queue entry arrived
	// without a raw hardware timestamp.
	ErrNoTimestamp = errors.New("missing raw hardware timestamp")
)

// RxFilter is a Linux HWTSTAMP_FILTER_* value for SIOCSHWTSTAMP.
type RxFilter int32

const (
	RxFilterNone         RxFilter = unix.HWTSTAMP_FILTER_NONE
	RxFilterAll          RxFilter = unix.HWTSTAMP_FILTER_ALL
	RxFilterPTPv2Event   RxFilter = unix.HWTSTAMP_FILTER_PTP_V2_EVENT
	RxFilterPTPv2L4Event RxFilter = unix.HWTSTAMP_FILTER_PTP_V2_L4_EVENT
)

// EnableHW enables hardware packet timestamping on ifname via SIOCSHWTSTAMP,
// trying each receive filter in turn. HWTSTAMP_TX_ON is requested for transmit.
// A driver response of HWTSTAMP_FILTER_ALL (or HWTSTAMP_FILTER_PTP_V2_EVENT
// when a more specific PTPv2 filter was requested) is accepted.
func EnableHW(ifname string, rxFilters ...RxFilter) error {
	if len(rxFilters) == 0 {
		return errors.New("sockts.EnableHW: at least one rxFilter is required")
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("sockts.EnableHW: socket: %w", err)
	}
	defer unix.Close(fd)

	var lastErr error
	for _, f := range rxFilters {
		cfg := unix.HwTstampConfig{Tx_type: unix.HWTSTAMP_TX_ON, Rx_filter: int32(f)}
		err := unix.IoctlSetHwTstamp(fd, ifname, &cfg)
		if err == nil {
			if cfg.Tx_type != unix.HWTSTAMP_TX_ON {
				lastErr = fmt.Errorf("SIOCSHWTSTAMP %s: driver set tx_type=%d, want %d", ifname, cfg.Tx_type, unix.HWTSTAMP_TX_ON)
				continue
			}
			if rxFilterAcceptable(f, RxFilter(cfg.Rx_filter)) {
				return nil
			}
			lastErr = fmt.Errorf("SIOCSHWTSTAMP %s: driver set rx_filter=%d, want %d", ifname, cfg.Rx_filter, f)
			continue
		}
		lastErr = fmt.Errorf("SIOCSHWTSTAMP %s (rx_filter=%d): %w", ifname, f, err)
		if errors.Is(err, unix.ERANGE) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL) {
			continue
		}
		return lastErr
	}
	return lastErr
}

func rxFilterAcceptable(requested, actual RxFilter) bool {
	if actual == requested || actual == RxFilterAll {
		return true
	}
	if requested == RxFilterPTPv2L4Event && actual == RxFilterPTPv2Event {
		return true
	}
	return false
}

// RxConn receives UDP datagrams with their hardware RX timestamps.
type RxConn struct {
	conn *net.UDPConn
	oob  []byte
}

// ListenRx binds a UDP IPv4 socket to port on ifname, joins the multicast
// group on that interface, and enables SO_TIMESTAMPING_NEW hardware RX
// timestamping.
func ListenRx(ifname string, group netip.Addr, port int) (*RxConn, error) {
	if !group.Is4() || !group.IsMulticast() {
		return nil, fmt.Errorf("sockts.ListenRx: %v is not an IPv4 multicast address", group)
	}
	iface, err := net.InterfaceByName(ifname)
	if err != nil {
		return nil, fmt.Errorf("sockts.ListenRx: %w", err)
	}
	var ctrlErr error
	lc := net.ListenConfig{
		Control: func(network, address string, c syscall.RawConn) error {
			return c.Control(func(fd uintptr) {
				ctrlErr = configureRxSocket(int(fd), ifname, iface.Index, group.As4())
			})
		},
	}
	pc, err := lc.ListenPacket(context.Background(), "udp4", fmt.Sprintf("0.0.0.0:%d", port))
	if err != nil {
		return nil, fmt.Errorf("sockts.ListenRx(%s, %v:%d): %w", ifname, group, port, err)
	}
	if ctrlErr != nil {
		pc.Close()
		return nil, fmt.Errorf("sockts.ListenRx(%s, %v:%d): %w", ifname, group, port, ctrlErr)
	}
	return &RxConn{
		conn: pc.(*net.UDPConn),
		oob:  make([]byte, 256),
	}, nil
}

func configureRxSocket(fd int, ifname string, ifindex int, group [4]byte) error {
	if err := unix.SetsockoptString(fd, unix.SOL_SOCKET, unix.SO_BINDTODEVICE, ifname); err != nil {
		return fmt.Errorf("SO_BINDTODEVICE %s: %w", ifname, err)
	}
	if err := unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_MULTICAST_ALL, 0); err != nil {
		return fmt.Errorf("IP_MULTICAST_ALL: %w", err)
	}
	mreq := &unix.IPMreqn{
		Multiaddr: group,
		Ifindex:   int32(ifindex),
	}
	if err := unix.SetsockoptIPMreqn(fd, unix.IPPROTO_IP, unix.IP_ADD_MEMBERSHIP, mreq); err != nil {
		return fmt.Errorf("IP_ADD_MEMBERSHIP: %w", err)
	}
	tsFlags := unix.SOF_TIMESTAMPING_RX_HARDWARE | unix.SOF_TIMESTAMPING_RAW_HARDWARE
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TIMESTAMPING_NEW, tsFlags); err != nil {
		return fmt.Errorf("SO_TIMESTAMPING_NEW: %w", err)
	}
	return nil
}

// Read receives one datagram and its raw hardware RX timestamp.
// If the packet arrived without a raw hardware timestamp, ErrNoTimestamp is returned.
func (c *RxConn) Read(b []byte) (n int, ts ptime.Time, from netip.AddrPort, err error) {
	var oobn int
	n, oobn, _, from, err = c.conn.ReadMsgUDPAddrPort(b, c.oob)
	if err != nil {
		return 0, 0, netip.AddrPort{}, err
	}
	ts, ok, err := parseRxTimestamp(c.oob[:oobn])
	if err != nil {
		return n, 0, from, err
	}
	if !ok {
		return n, 0, from, ErrNoTimestamp
	}
	return n, ts, from, nil
}

// Close closes the underlying UDP socket.
func (c *RxConn) Close() error {
	return c.conn.Close()
}

// TxConn sends UDP datagrams and reads their hardware TX timestamps from the
// socket error queue. It must be used and closed by a single goroutine.
type TxConn struct {
	fd     int
	dst    *unix.SockaddrInet4
	nextID uint32
	oob    []byte

	wakeMu     sync.Mutex
	wakeFD     int
	wakeClosed bool
}

// DialTx creates a UDP IPv4 socket bound to ifname for hardware-timestamped
// multicast transmission to dst. It is a plain file descriptor rather than a
// net.UDPConn, because Go's netpoller cannot wait for the error queue alone.
func DialTx(ifname string, dst netip.AddrPort) (*TxConn, error) {
	if !dst.Addr().Is4() {
		return nil, fmt.Errorf("sockts.DialTx: %v is not an IPv4 address", dst.Addr())
	}
	iface, err := net.InterfaceByName(ifname)
	if err != nil {
		return nil, fmt.Errorf("sockts.DialTx: %w", err)
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, unix.IPPROTO_UDP)
	if err != nil {
		return nil, fmt.Errorf("sockts.DialTx: socket: %w", err)
	}
	if err := configureTxSocket(fd, ifname, iface.Index); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("sockts.DialTx(%s): %w", ifname, err)
	}
	wakeFD, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	if err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("sockts.DialTx: eventfd: %w", err)
	}
	return &TxConn{
		fd:     fd,
		dst:    &unix.SockaddrInet4{Port: int(dst.Port()), Addr: dst.Addr().As4()},
		oob:    make([]byte, 256),
		wakeFD: wakeFD,
	}, nil
}

func configureTxSocket(fd int, ifname string, ifindex int) error {
	if err := unix.SetsockoptString(fd, unix.SOL_SOCKET, unix.SO_BINDTODEVICE, ifname); err != nil {
		return fmt.Errorf("SO_BINDTODEVICE %s: %w", ifname, err)
	}
	mreq := &unix.IPMreqn{Ifindex: int32(ifindex)}
	if err := unix.SetsockoptIPMreqn(fd, unix.IPPROTO_IP, unix.IP_MULTICAST_IF, mreq); err != nil {
		return fmt.Errorf("IP_MULTICAST_IF: %w", err)
	}
	if err := unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_MULTICAST_LOOP, 0); err != nil {
		return fmt.Errorf("IP_MULTICAST_LOOP: %w", err)
	}
	tsFlags := unix.SOF_TIMESTAMPING_TX_HARDWARE |
		unix.SOF_TIMESTAMPING_RAW_HARDWARE |
		unix.SOF_TIMESTAMPING_OPT_TSONLY |
		unix.SOF_TIMESTAMPING_OPT_ID
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TIMESTAMPING_NEW, tsFlags); err != nil {
		return fmt.Errorf("SO_TIMESTAMPING_NEW: %w", err)
	}
	return nil
}

// WriteTimestamped sends b and waits up to timeout (or ctx cancellation) for
// its raw hardware TX timestamp on the socket error queue.
func (c *TxConn) WriteTimestamped(ctx context.Context, b []byte, timeout time.Duration) (ptime.Time, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	c.drainErrQueue()
	expectedID := c.nextID
	for {
		err := unix.Sendto(c.fd, b, 0, c.dst)
		if errors.Is(err, unix.EINTR) {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("sendto: %w", err)
		}
		break
	}
	c.nextID++

	stop := context.AfterFunc(ctx, c.signalWake)
	defer stop()

	deadline := time.Now().Add(timeout)
	fds := []unix.PollFd{
		{Fd: int32(c.fd), Events: unix.POLLERR},
		{Fd: int32(c.wakeFD), Events: unix.POLLIN},
	}

	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			return 0, ErrTimestampTimeout
		}
		ts := unix.NsecToTimespec(rem.Nanoseconds())
		fds[0].Revents = 0
		fds[1].Revents = 0
		n, err := unix.Ppoll(fds, &ts, nil)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				if ctx.Err() != nil {
					return 0, ctx.Err()
				}
				continue
			}
			return 0, fmt.Errorf("ppoll: %w", err)
		}
		if fds[1].Revents&unix.POLLIN != 0 {
			c.drainWake()
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		if n == 0 {
			return 0, ErrTimestampTimeout
		}
		if fds[0].Revents&unix.POLLERR == 0 {
			continue
		}
		for {
			_, oobn, _, _, err := unix.Recvmsg(c.fd, nil, c.oob, unix.MSG_ERRQUEUE|unix.MSG_DONTWAIT)
			if err != nil {
				if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
					break
				}
				if errors.Is(err, unix.EINTR) {
					continue
				}
				return 0, fmt.Errorf("recvmsg(MSG_ERRQUEUE): %w", err)
			}
			pktTS, hasTS, ee, hasEE, err := parseErrQueue(c.oob[:oobn])
			if err != nil {
				return 0, err
			}
			if !hasEE || ee.Origin != unix.SO_EE_ORIGIN_TIMESTAMPING {
				continue
			}
			if int32(ee.Data-expectedID) < 0 {
				// Late timestamp from a previously timed-out send; ignore.
				continue
			}
			if ee.Data != expectedID {
				// Resync if a prior failed sendto bumped sk_tskey.
				c.nextID = ee.Data + 1
			}
			if !hasTS {
				return 0, ErrNoTimestamp
			}
			return pktTS, nil
		}
	}
}

func (c *TxConn) drainErrQueue() {
	for {
		_, _, _, _, err := unix.Recvmsg(c.fd, nil, c.oob, unix.MSG_ERRQUEUE|unix.MSG_DONTWAIT)
		if err != nil {
			return
		}
	}
}

func (c *TxConn) signalWake() {
	c.wakeMu.Lock()
	defer c.wakeMu.Unlock()
	if c.wakeClosed {
		return
	}
	var one [8]byte
	binary.NativeEndian.PutUint64(one[:], 1)
	_, _ = unix.Write(c.wakeFD, one[:])
}

func (c *TxConn) drainWake() {
	var buf [8]byte
	_, _ = unix.Read(c.wakeFD, buf[:])
}

// Close closes the socket and internal wakeup eventfd.
// Must be called from the same goroutine that calls WriteTimestamped, after
// WriteTimestamped has returned.
func (c *TxConn) Close() error {
	c.wakeMu.Lock()
	c.wakeClosed = true
	wakeErr := unix.Close(c.wakeFD)
	c.wakeMu.Unlock()
	sockErr := unix.Close(c.fd)
	return errors.Join(sockErr, wakeErr)
}

// DialMulticast returns a UDP IPv4 socket for multicast transmission on ifname
// to dst. If localPort > 0, the socket binds to that local UDP port.
func DialMulticast(ifname string, localPort int, dst netip.AddrPort) (*net.UDPConn, error) {
	if !dst.Addr().Is4() {
		return nil, fmt.Errorf("sockts.DialMulticast: %v is not an IPv4 address", dst.Addr())
	}
	iface, err := net.InterfaceByName(ifname)
	if err != nil {
		return nil, fmt.Errorf("sockts.DialMulticast: %w", err)
	}
	var ctrlErr error
	d := net.Dialer{
		Control: func(network, address string, c syscall.RawConn) error {
			return c.Control(func(fd uintptr) {
				ctrlErr = configureMulticastTxSocket(int(fd), ifname, iface.Index)
			})
		},
	}
	if localPort > 0 {
		d.LocalAddr = &net.UDPAddr{Port: localPort}
	}
	conn, err := d.Dial("udp4", dst.String())
	if err != nil {
		return nil, fmt.Errorf("sockts.DialMulticast(%s, %v): %w", ifname, dst, err)
	}
	if ctrlErr != nil {
		conn.Close()
		return nil, fmt.Errorf("sockts.DialMulticast(%s, %v): %w", ifname, dst, ctrlErr)
	}
	return conn.(*net.UDPConn), nil
}

func configureMulticastTxSocket(fd int, ifname string, ifindex int) error {
	if err := unix.SetsockoptString(fd, unix.SOL_SOCKET, unix.SO_BINDTODEVICE, ifname); err != nil {
		return fmt.Errorf("SO_BINDTODEVICE %s: %w", ifname, err)
	}
	mreq := &unix.IPMreqn{Ifindex: int32(ifindex)}
	if err := unix.SetsockoptIPMreqn(fd, unix.IPPROTO_IP, unix.IP_MULTICAST_IF, mreq); err != nil {
		return fmt.Errorf("IP_MULTICAST_IF: %w", err)
	}
	if err := unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_MULTICAST_LOOP, 0); err != nil {
		return fmt.Errorf("IP_MULTICAST_LOOP: %w", err)
	}
	return nil
}

// scmTimestamping64Size is the size of struct scm_timestamping64:
// three struct __kernel_timespec { int64 tv_sec; int64 tv_nsec; }.
const scmTimestamping64Size = 3 * 16

func parseRxTimestamp(oob []byte) (ptime.Time, bool, error) {
	cmsgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return 0, false, fmt.Errorf("ParseSocketControlMessage: %w", err)
	}
	for _, cm := range cmsgs {
		if cm.Header.Level == unix.SOL_SOCKET && cm.Header.Type == unix.SO_TIMESTAMPING_NEW {
			return decodeRawHWTimestamp64(cm.Data)
		}
	}
	return 0, false, nil
}

func parseErrQueue(oob []byte) (ts ptime.Time, hasTS bool, ee unix.SockExtendedErr, hasEE bool, err error) {
	cmsgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return 0, false, ee, false, fmt.Errorf("ParseSocketControlMessage: %w", err)
	}
	for _, cm := range cmsgs {
		switch {
		case cm.Header.Level == unix.SOL_SOCKET && cm.Header.Type == unix.SO_TIMESTAMPING_NEW:
			ts, hasTS, err = decodeRawHWTimestamp64(cm.Data)
			if err != nil {
				return 0, false, ee, false, err
			}
		case cm.Header.Level == unix.SOL_IP && cm.Header.Type == unix.IP_RECVERR:
			ee, err = decodeSockExtendedErr(cm.Data)
			if err != nil {
				return 0, false, ee, false, err
			}
			hasEE = true
		}
	}
	return ts, hasTS, ee, hasEE, nil
}

func decodeRawHWTimestamp64(data []byte) (ptime.Time, bool, error) {
	if len(data) < scmTimestamping64Size {
		return 0, false, fmt.Errorf("SO_TIMESTAMPING_NEW payload too short: %d bytes", len(data))
	}
	// ts[2] is the raw hardware timestamp (bytes 32..47).
	sec := int64(binary.NativeEndian.Uint64(data[32:40]))
	nsec := int64(binary.NativeEndian.Uint64(data[40:48]))
	if sec == 0 && nsec == 0 {
		return 0, false, nil
	}
	if sec < 0 || nsec < 0 || nsec >= 1_000_000_000 {
		return 0, false, fmt.Errorf("invalid hardware timestamp: sec=%d nsec=%d", sec, nsec)
	}
	return ptime.Time(sec*1_000_000_000 + nsec), true, nil
}

func decodeSockExtendedErr(data []byte) (unix.SockExtendedErr, error) {
	var ee unix.SockExtendedErr
	if len(data) < 16 {
		return ee, fmt.Errorf("IP_RECVERR payload too short: %d bytes", len(data))
	}
	ee.Errno = binary.NativeEndian.Uint32(data[0:4])
	ee.Origin = data[4]
	ee.Type = data[5]
	ee.Code = data[6]
	ee.Pad = data[7]
	ee.Info = binary.NativeEndian.Uint32(data[8:12])
	ee.Data = binary.NativeEndian.Uint32(data[12:16])
	return ee, nil
}
