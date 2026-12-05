//go:build linux

package sockts

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"syscall"
	"time"
	"unsafe"

	"github.com/jclark/satpulse/gps/ptime"
	"golang.org/x/sys/unix"
)

var (
	// ErrNoTimestamp is returned when a packet or error-queue entry arrived
	// without a raw hardware timestamp.
	ErrNoTimestamp = errors.New("missing raw hardware timestamp")

	// ErrBadTimestamp is wrapped by the error returned when a packet
	// arrived with a timestamp control message that cannot be parsed.
	ErrBadTimestamp = errors.New("bad hardware timestamp")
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
// when a more specific PTPv2 filter was requested) is accepted. If none is,
// it restores the configuration the interface had, if the driver reports it
// with SIOCGHWTSTAMP, so that a failure does not disturb another program
// using hardware timestamps on the interface.
func EnableHW(ifname string, rxFilters ...RxFilter) error {
	if len(rxFilters) == 0 {
		panic("sockts.EnableHW: at least one rxFilter is required")
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("sockts.EnableHW: socket: %w", err)
	}
	defer unix.Close(fd)
	prev, getErr := unix.IoctlGetHwTstamp(fd, ifname)
	changed := false
	restore := func() {
		if changed && getErr == nil {
			unix.IoctlSetHwTstamp(fd, ifname, prev)
		}
	}
	var lastErr error
	for _, f := range rxFilters {
		cfg := unix.HwTstampConfig{Tx_type: unix.HWTSTAMP_TX_ON, Rx_filter: int32(f)}
		err := unix.IoctlSetHwTstamp(fd, ifname, &cfg)
		if err == nil {
			changed = true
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
		restore()
		return lastErr
	}
	restore()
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

// TxType is a Linux HWTSTAMP_TX_* value for SIOCSHWTSTAMP.
type TxType int32

// ReadHW returns the hardware timestamping configuration of ifname via
// SIOCGHWTSTAMP, without changing it.
func ReadHW(ifname string) (TxType, RxFilter, error) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return 0, 0, fmt.Errorf("sockts.ReadHW: socket: %w", err)
	}
	defer unix.Close(fd)
	cfg, err := unix.IoctlGetHwTstamp(fd, ifname)
	if err != nil {
		return 0, 0, fmt.Errorf("SIOCGHWTSTAMP %s: %w", ifname, err)
	}
	return TxType(cfg.Tx_type), RxFilter(cfg.Rx_filter), nil
}

// TSInfo is the timestamping capabilities of a network interface, as
// ETHTOOL_GET_TS_INFO reports them.
type TSInfo struct {
	Timestamping uint32 // SOF_TIMESTAMPING_* flags
	PHCIndex     int    // -1 if the interface has no PHC
	TxTypes      uint32 // bit n is set if TxType n is supported
	RxFilters    uint32 // bit n is set if RxFilter n is supported
}

// ReadTSInfo returns the timestamping capabilities of ifname.
func ReadTSInfo(ifname string) (TSInfo, error) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return TSInfo{}, fmt.Errorf("sockts.ReadTSInfo: socket: %w", err)
	}
	defer unix.Close(fd)
	info, err := unix.IoctlGetEthtoolTsInfo(fd, ifname)
	if err != nil {
		return TSInfo{}, fmt.Errorf("ETHTOOL_GET_TS_INFO %s: %w", ifname, err)
	}
	return TSInfo{
		Timestamping: info.So_timestamping,
		PHCIndex:     int(info.Phc_index),
		TxTypes:      info.Tx_types,
		RxFilters:    info.Rx_filters,
	}, nil
}

// SupportedTxTypes returns the TxTypes whose bits are set in info.TxTypes.
func (info TSInfo) SupportedTxTypes() []TxType {
	var types []TxType
	for i := range 32 {
		if info.TxTypes&(1<<i) != 0 {
			types = append(types, TxType(i))
		}
	}
	return types
}

// SupportedRxFilters returns the RxFilters whose bits are set in
// info.RxFilters.
func (info TSInfo) SupportedRxFilters() []RxFilter {
	var filters []RxFilter
	for i := range 32 {
		if info.RxFilters&(1<<i) != 0 {
			filters = append(filters, RxFilter(i))
		}
	}
	return filters
}

var txTypeNames = map[TxType]string{
	unix.HWTSTAMP_TX_OFF:          "OFF",
	unix.HWTSTAMP_TX_ON:           "ON",
	unix.HWTSTAMP_TX_ONESTEP_SYNC: "ONESTEP_SYNC",
	unix.HWTSTAMP_TX_ONESTEP_P2P:  "ONESTEP_P2P",
}

// String returns the name of t without its HWTSTAMP_TX_ prefix, or its
// number if it has no name.
func (t TxType) String() string {
	if s, ok := txTypeNames[t]; ok {
		return s
	}
	return fmt.Sprintf("%d", int32(t))
}

var rxFilterNames = map[RxFilter]string{
	unix.HWTSTAMP_FILTER_NONE:                "NONE",
	unix.HWTSTAMP_FILTER_ALL:                 "ALL",
	unix.HWTSTAMP_FILTER_SOME:                "SOME",
	unix.HWTSTAMP_FILTER_PTP_V1_L4_EVENT:     "PTP_V1_L4_EVENT",
	unix.HWTSTAMP_FILTER_PTP_V1_L4_SYNC:      "PTP_V1_L4_SYNC",
	unix.HWTSTAMP_FILTER_PTP_V1_L4_DELAY_REQ: "PTP_V1_L4_DELAY_REQ",
	unix.HWTSTAMP_FILTER_PTP_V2_L4_EVENT:     "PTP_V2_L4_EVENT",
	unix.HWTSTAMP_FILTER_PTP_V2_L4_SYNC:      "PTP_V2_L4_SYNC",
	unix.HWTSTAMP_FILTER_PTP_V2_L4_DELAY_REQ: "PTP_V2_L4_DELAY_REQ",
	unix.HWTSTAMP_FILTER_PTP_V2_L2_EVENT:     "PTP_V2_L2_EVENT",
	unix.HWTSTAMP_FILTER_PTP_V2_L2_SYNC:      "PTP_V2_L2_SYNC",
	unix.HWTSTAMP_FILTER_PTP_V2_L2_DELAY_REQ: "PTP_V2_L2_DELAY_REQ",
	unix.HWTSTAMP_FILTER_PTP_V2_EVENT:        "PTP_V2_EVENT",
	unix.HWTSTAMP_FILTER_PTP_V2_SYNC:         "PTP_V2_SYNC",
	unix.HWTSTAMP_FILTER_PTP_V2_DELAY_REQ:    "PTP_V2_DELAY_REQ",
	unix.HWTSTAMP_FILTER_NTP_ALL:             "NTP_ALL",
}

// String returns the name of f without its HWTSTAMP_FILTER_ prefix, or its
// number if it has no name.
func (f RxFilter) String() string {
	if s, ok := rxFilterNames[f]; ok {
		return s
	}
	return fmt.Sprintf("%d", int32(f))
}

var timestampingFlagNames = []struct {
	flag uint32
	name string
}{
	{unix.SOF_TIMESTAMPING_TX_HARDWARE, "TX_HARDWARE"},
	{unix.SOF_TIMESTAMPING_TX_SOFTWARE, "TX_SOFTWARE"},
	{unix.SOF_TIMESTAMPING_RX_HARDWARE, "RX_HARDWARE"},
	{unix.SOF_TIMESTAMPING_RX_SOFTWARE, "RX_SOFTWARE"},
	{unix.SOF_TIMESTAMPING_SOFTWARE, "SOFTWARE"},
	{unix.SOF_TIMESTAMPING_SYS_HARDWARE, "SYS_HARDWARE"},
	{unix.SOF_TIMESTAMPING_RAW_HARDWARE, "RAW_HARDWARE"},
	{unix.SOF_TIMESTAMPING_OPT_ID, "OPT_ID"},
	{unix.SOF_TIMESTAMPING_TX_SCHED, "TX_SCHED"},
	{unix.SOF_TIMESTAMPING_TX_ACK, "TX_ACK"},
	{unix.SOF_TIMESTAMPING_OPT_CMSG, "OPT_CMSG"},
	{unix.SOF_TIMESTAMPING_OPT_TSONLY, "OPT_TSONLY"},
	{unix.SOF_TIMESTAMPING_OPT_STATS, "OPT_STATS"},
	{unix.SOF_TIMESTAMPING_OPT_PKTINFO, "OPT_PKTINFO"},
	{unix.SOF_TIMESTAMPING_OPT_TX_SWHW, "OPT_TX_SWHW"},
	{unix.SOF_TIMESTAMPING_BIND_PHC, "BIND_PHC"},
	{unix.SOF_TIMESTAMPING_OPT_ID_TCP, "OPT_ID_TCP"},
}

// TimestampingFlagNames returns the names of the SOF_TIMESTAMPING_* flags
// set in flags, without their prefix, followed by any other bits in hex.
func TimestampingFlagNames(flags uint32) []string {
	names := []string{}
	for _, f := range timestampingFlagNames {
		if flags&f.flag != 0 {
			names = append(names, f.name)
			flags &^= f.flag
		}
	}
	if flags != 0 {
		names = append(names, fmt.Sprintf("0x%x", flags))
	}
	return names
}

// RxConn receives UDP datagrams with their hardware RX timestamps.
type RxConn struct {
	conn *net.UDPConn
	oob  []byte
}

// ListenRx binds a UDP IPv4 socket to the multicast group and port on
// ifname, joins the group on that interface, and enables SO_TIMESTAMPING_NEW
// hardware RX timestamping. The socket receives only datagrams sent to the
// group. It sets SO_REUSEADDR, so that other programs can bind the same port:
// each gets a copy of a multicast datagram, but a unicast datagram goes to
// only one socket bound to the port, so binding the group rather than the
// wildcard address leaves unicast to the others.
func ListenRx(ifname string, group netip.Addr, port int) (*RxConn, error) {
	if !group.Is4() || !group.IsMulticast() {
		panic(fmt.Sprintf("sockts.ListenRx: %v is not an IPv4 multicast address", group))
	}
	iface, err := net.InterfaceByName(ifname)
	if err != nil {
		return nil, fmt.Errorf("sockts.ListenRx: %w", err)
	}
	lc := net.ListenConfig{
		Control: func(network, address string, c syscall.RawConn) error {
			var cfgErr error
			if err := c.Control(func(fd uintptr) {
				cfgErr = configureRxSocket(int(fd), ifname, iface.Index, group.As4())
			}); err != nil {
				return err
			}
			return cfgErr
		},
	}
	pc, err := lc.ListenPacket(context.Background(), "udp4", netip.AddrPortFrom(group, uint16(port)).String())
	if err != nil {
		return nil, fmt.Errorf("sockts.ListenRx(%s, %v:%d): %w", ifname, group, port, err)
	}
	return &RxConn{
		conn: pc.(*net.UDPConn),
		oob:  make([]byte, 256),
	}, nil
}

func configureRxSocket(fd int, ifname string, ifindex int, group [4]byte) error {
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err != nil {
		return fmt.Errorf("SO_REUSEADDR: %w", err)
	}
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
// If its timestamp cannot be parsed, an error wrapping ErrBadTimestamp is
// returned. With either, n and from describe the datagram received.
func (c *RxConn) Read(b []byte) (n int, ts ptime.Time, from netip.AddrPort, err error) {
	var oobn int
	n, oobn, _, from, err = c.conn.ReadMsgUDPAddrPort(b, c.oob)
	if err != nil {
		return 0, 0, netip.AddrPort{}, err
	}
	ts, ok, err := parseRxTimestamp(c.oob[:oobn])
	if err != nil {
		return n, 0, from, fmt.Errorf("%w: %w", ErrBadTimestamp, err)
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
// socket error queue. Each datagram sent has a key, and its timestamp is
// reported with the same key. Send may be called concurrently with
// TimestampAvailable and ReadTimestamp, but each method must not be called
// concurrently with itself, and Close only after all calls have returned.
type TxConn struct {
	fd         int
	dst        *unix.SockaddrInet4
	noExplicit bool   // the kernel rejected SCM_TS_OPT_ID
	nextKey    uint32 // the socket counter's next key, used when noExplicit
	cmsg       []byte
	oob        []byte
}

// DialTx creates a UDP IPv4 socket bound to ifname for hardware-timestamped
// multicast transmission to dst. It is a plain file descriptor rather than a
// net.UDPConn, because Go's netpoller cannot wait for the error queue alone.
func DialTx(ifname string, dst netip.AddrPort) (*TxConn, error) {
	if !dst.Addr().Is4() {
		panic(fmt.Sprintf("sockts.DialTx: %v is not an IPv4 address", dst.Addr()))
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
	return &TxConn{
		fd:   fd,
		dst:  &unix.SockaddrInet4{Port: int(dst.Port()), Addr: dst.Addr().As4()},
		cmsg: make([]byte, unix.CmsgSpace(4)),
		oob:  make([]byte, 256),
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

// Send sends b without blocking, giving its TX timestamp key with an
// SCM_TS_OPT_ID control message, and returns the key its timestamp will
// carry. A kernel without SCM_TS_OPT_ID (before Linux 6.13) rejects the
// control message with EINVAL. Send then sends b again without it, and from
// then on returns the key that SOF_TIMESTAMPING_OPT_ID's per-socket counter
// gives b: the number of datagrams sent before it on the socket. A failed
// send may still use up a counter key in the kernel. If the socket's send
// buffer is full, Send fails.
func (c *TxConn) Send(b []byte, key uint32) (uint32, error) {
	if !c.noExplicit {
		h := (*unix.Cmsghdr)(unsafe.Pointer(&c.cmsg[0]))
		h.Level = unix.SOL_SOCKET
		h.Type = unix.SCM_TS_OPT_ID
		h.SetLen(unix.CmsgLen(4))
		binary.NativeEndian.PutUint32(c.cmsg[unix.CmsgLen(0):], key)
		err := c.sendmsg(b, c.cmsg)
		if err == nil {
			return key, nil
		}
		if !errors.Is(err, unix.EINVAL) {
			return 0, fmt.Errorf("sendmsg: %w", err)
		}
		// Set before sending again, so that if this send fails too,
		// ExplicitKeys tells the caller that it may have used up a key.
		c.noExplicit = true
	}
	if err := c.sendmsg(b, nil); err != nil {
		return 0, fmt.Errorf("sendmsg: %w", err)
	}
	key = c.nextKey
	c.nextKey++
	return key, nil
}

func (c *TxConn) sendmsg(b, oob []byte) error {
	for {
		err := unix.Sendmsg(c.fd, b, oob, c.dst, unix.MSG_DONTWAIT)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

// ExplicitKeys reports whether Send gives each datagram the key it was
// passed. It is true until a send finds that the kernel does not support
// SCM_TS_OPT_ID.
func (c *TxConn) ExplicitKeys() bool {
	return !c.noExplicit
}

// TimestampAvailable waits up to timeout for an entry in the error queue,
// and reports whether there is one.
func (c *TxConn) TimestampAvailable(timeout time.Duration) bool {
	fds := []unix.PollFd{{Fd: int32(c.fd), Events: unix.POLLERR}}
	ts := unix.NsecToTimespec(timeout.Nanoseconds())
	n, err := unix.Ppoll(fds, &ts, nil)
	return err == nil && n == 1 && fds[0].Revents&unix.POLLERR != 0
}

// ReadTimestamp reads one TX timestamp from the error queue without
// blocking. It returns ok false if there is none. An entry without a raw
// hardware timestamp gives ErrNoTimestamp with ok true and the entry's key;
// any other error means the error queue could not be read.
func (c *TxConn) ReadTimestamp() (ts ptime.Time, key uint32, ok bool, err error) {
	for {
		_, oobn, _, _, err := unix.Recvmsg(c.fd, nil, c.oob, unix.MSG_ERRQUEUE|unix.MSG_DONTWAIT)
		if err != nil {
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
				return 0, 0, false, nil
			}
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return 0, 0, false, fmt.Errorf("recvmsg(MSG_ERRQUEUE): %w", err)
		}
		ts, hasTS, ee, hasEE, err := parseErrQueue(c.oob[:oobn])
		if err != nil {
			return 0, 0, false, err
		}
		if !hasEE || ee.Origin != unix.SO_EE_ORIGIN_TIMESTAMPING {
			continue
		}
		if !hasTS {
			return 0, ee.Data, true, ErrNoTimestamp
		}
		return ts, ee.Data, true, nil
	}
}

// Close closes the socket.
func (c *TxConn) Close() error {
	return unix.Close(c.fd)
}

// DialMulticast returns a UDP IPv4 socket for multicast transmission on ifname
// to dst. If localPort > 0, the socket binds to that local UDP port, with
// SO_REUSEADDR, so that other programs can bind the same port.
func DialMulticast(ifname string, localPort int, dst netip.AddrPort) (*net.UDPConn, error) {
	if !dst.Addr().Is4() {
		panic(fmt.Sprintf("sockts.DialMulticast: %v is not an IPv4 address", dst.Addr()))
	}
	iface, err := net.InterfaceByName(ifname)
	if err != nil {
		return nil, fmt.Errorf("sockts.DialMulticast: %w", err)
	}
	d := net.Dialer{
		Control: func(network, address string, c syscall.RawConn) error {
			var cfgErr error
			if err := c.Control(func(fd uintptr) {
				cfgErr = configureMulticastTxSocket(int(fd), ifname, iface.Index)
			}); err != nil {
				return err
			}
			return cfgErr
		},
	}
	if localPort > 0 {
		d.LocalAddr = &net.UDPAddr{Port: localPort}
	}
	conn, err := d.Dial("udp4", dst.String())
	if err != nil {
		return nil, fmt.Errorf("sockts.DialMulticast(%s, %v): %w", ifname, dst, err)
	}
	return conn.(*net.UDPConn), nil
}

func configureMulticastTxSocket(fd int, ifname string, ifindex int) error {
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err != nil {
		return fmt.Errorf("SO_REUSEADDR: %w", err)
	}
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
		if cm.Header.Level == unix.SOL_SOCKET && cm.Header.Type == unix.SO_TIMESTAMPING_NEW {
			ts, hasTS, err = decodeRawHWTimestamp64(cm.Data)
			if err != nil {
				return 0, false, ee, false, err
			}
		} else if cm.Header.Level == unix.SOL_IP && cm.Header.Type == unix.IP_RECVERR {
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
	if sec < 0 || nsec < 0 || nsec >= 1_000_000_000 || sec > (math.MaxInt64-nsec)/1_000_000_000 {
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
