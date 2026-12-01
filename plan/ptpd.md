# Minimal PTP server (#N)

Add `satpulseptpd`, a minimal PTP grandmaster that can replace ptp4l for
the common SatPulse setup: satpulsed disciplines the PHC from GNSS, and a
PTP server distributes that time over the network using the NIC's hardware
timestamps. It is a separate daemon. satpulsed drives it exactly as it
drives ptp4l today, by sending GRANDMASTER_SETTINGS_NP over a Unix datagram
socket.

One motivation is interoperability with the Windows PTP client, which needs
PTPv2.0 headers (`docs/howtos/ptp-windows.md` says to use LinuxPTP 3.1.1
because 4.x does not interoperate).

## Scope

The first version is deliberately minimal:

- server only: no client, no BMCA; it is always master
- end-to-end delay mechanism, two-step
- UDP over IPv4, multicast only (224.0.1.129, event port 319, general port 320)
- hardware timestamping only
- one network interface
- no leap seconds: the UTC offset is fixed at 37 s (#502)
- Linux only

Not in the first version: unicast or hybrid E2E (unicast Delay_Resp),
P2P, one-step, IPv6, L2 transport, multiple interfaces, software
timestamps, receive-worker fan-out with `SO_REUSEPORT`, BPF filtering,
metrics.

## Prerequisite: `time/lib/ptp` (done, branch `ptp-lib`)

A pure refactor with no behaviour change. The IEEE 1588 types that are not
specific to management messages moved from `time/lib/pmc` to a new package
`time/lib/ptp`, and callers import them from there directly (no forwarding
aliases in `pmc`):

- from `pmc/datatypes.go`: `ClockIdentity`, `PortIdentity`, `ClockQuality`,
  `ClockClass*`, `ClockAccuracy` and its constants, `TimeInterval`,
  `DurationToClockAccuracy`, `AdevToOffsetScaledLogVariance`,
  `OffsetScaledLogVarianceUnknown` (with their tests)
- from `pmc/msg.go`: `Header`, `MessageType`, `Control`
- from `pmc/mid.go`: `TimeFlags` and `TimeSource` with their constants

`pmc.MgmtMsgPrefix` embeds `ptp.Header`. This lands as its own PR before any
server code.

## Additions to `time/lib/ptp`

Using the same `encoding/binary` struct style as `pmc`; no hand-written
zero-allocation encoders.

- `Timestamp`: `SecondsMSB uint16`, `SecondsLSB uint32`, `Nanoseconds
  uint32` (10 bytes, the same layout as linuxptp's `struct Timestamp`), with
  conversion to and from `ptime.Time`. `gps/ptime` defines `Time` as
  nanoseconds in TAI since 1970-01-01T00:00:00 TAI, which is the PTP
  timescale and epoch, so the conversion has no offset. `time/` may import
  `gps/`, as `time/lib/ntpshm` already does.
- Message types Sync (0x0), Delay_Req (0x1), Follow_Up (0x8), Delay_Resp
  (0x9), Announce (0xB), alongside the existing Management (0xD).
- Control values Sync 0, Delay_Req 1, Follow_Up 2, Delay_Resp 3, Management
  4, Other 5 (linuxptp 3.1.1 `enum control_field`).
- Flag bits in the first octet of `flagField`: twoStepFlag (bit 1),
  unicastFlag (bit 2). The second octet is the existing `TimeFlags`.
- Message structs: Sync and Delay_Req (header + originTimestamp, 44 bytes),
  Follow_Up (header + preciseOriginTimestamp, 44 bytes), Delay_Resp (header +
  receiveTimestamp + requestingPortIdentity, 54 bytes), Announce (header +
  originTimestamp, currentUtcOffset, reserved, grandmasterPriority1,
  grandmasterClockQuality, grandmasterPriority2, grandmasterIdentity,
  stepsRemoved, timeSource, 64 bytes).

These are OS-independent and unit-tested against byte strings.

## PTP version: 2.0 or 2.1

Selected by a config option, `ptpMinorVersion` (0 or 1), named after
ptp4l's `ptp_minor_version`. If it is not set, it depends on the hardware
(see below).

- 0: header version byte 0x02, and controlField set per message type as in
  the table above. This is what linuxptp 3.1.1 sends.
- 1: header version byte 0x12, and controlField 0. This is what linuxptp
  4.x sends.

The two linuxptp changes are separate commits: "Bump to IEEE 1588-2019
version" (2a2532d) and "Set controlField to zero in message headers"
(c377813, which cites IEEE 1588-2019 and 802.1AS-2020). linuxptp 4.x's
`ptp_minor_version 0` changes only the version byte and still sends
controlField 0, so it is not equivalent to 3.1.1. Coupling the two in one
option is what makes 0 behave like 3.1.1.

Both settings are needed: 1 is the current standard, 0 is needed for the
Windows client and for the BCM54210PE PHY on the CM4/CM5, which does not
timestamp PTPv2.1 packets.

On receive, accept any minor version as linuxptp does (it checks only the
low nibble of the version byte), and ignore controlField.

## Messages sent

All messages carry the configured domainNumber, majorSdoId and minorSdoId,
and sourcePortIdentity = (clockIdentity, 1).

- **Sync** to 224.0.1.129:319 every 2^logSyncInterval s; twoStepFlag set;
  originTimestamp zero; logMessageInterval = logSyncInterval. Sync and
  Follow_Up share one sequenceId counter.
- **Follow_Up** to 224.0.1.129:320 after the Sync's TX timestamp is read;
  same sequenceId as the Sync; preciseOriginTimestamp = TX hardware
  timestamp + egressLatency; logMessageInterval = logSyncInterval. If the TX
  timestamp does not arrive within txTimestampTimeout, the Follow_Up is
  skipped and the miss logged (rate limited).
- **Delay_Resp** to 224.0.1.129:320 for each Delay_Req received;
  sequenceId, domainNumber and correctionField copied from the Delay_Req;
  receiveTimestamp = RX hardware timestamp - ingressLatency;
  requestingPortIdentity = the Delay_Req's sourcePortIdentity;
  logMessageInterval = logMinDelayReqInterval. This matches linuxptp 3.1.1
  `process_delay_req`. Delay_Req with a different domain or majorSdoId is
  ignored.
- **Announce** to 224.0.1.129:320 every 2^logAnnounceInterval s, with its
  own sequenceId counter. clockQuality, timeSource and the
  timeTraceable, frequencyTraceable and ptpTimescale flags come from the
  current grandmaster settings; currentUtcOffset is always 37 and
  currentUtcOffsetValid is always set, since the offset can no longer
  change; leap59 and leap61 are never set. grandmasterPriority1/2 come
  from config; grandmasterIdentity = own clockIdentity; stepsRemoved 0.

ingressLatency and egressLatency (ns, default 0) follow ptp4l's options of
the same name: egressLatency is added to TX timestamps, ingressLatency is
subtracted from RX timestamps. They are needed for PHYs such as the CM4/CM5
BCM54210PE.

## Grandmaster settings from satpulsed

satpulseptpd listens on a unixgram socket at `udsAddress` (removing a stale
socket file first). It handles management messages using `time/lib/pmc`:

- SET GRANDMASTER_SETTINGS_NP: store the settings, reply with a RESPONSE
  carrying the stored value. The currentUtcOffset, currentUtcOffsetValid,
  leap59 and leap61 fields are not taken from the SET: the stored value
  has 37, valid, and no leap, so a GET shows what Announce sends. (ptpgm
  does not inspect the value in the response.)
- GET GRANDMASTER_SETTINGS_NP: reply with the current value.
- anything else: reply with a MANAGEMENT_ERROR_STATUS (NO_SUCH_ID).

Replies go to the sender's address with action RESPONSE, the request's
sequenceId, and targetPortIdentity = the request's sourcePortIdentity;
`pmc.Client.Recv` checks the sequenceId, target port number and action.
This needs the server side of `pmc` (unmarshal a SET or GET, build a
response), which is small. `pmc.UnmarshalMgmtMsg` currently expects a value
after the management ID, so it fails on a GET, which has none; it needs to
accept an empty GET.

Pointing satpulsed's `[ptp.ptp4l] udsAddress` at this socket needs no
satpulsed change, and `satpulsetool pmc` works against it too.

Until the first SET, satpulseptpd advertises what ptp4l does with the
`configs/ptp4l.conf` SatPulse ships: clockClass 52, clockAccuracy 0xFE,
offsetScaledLogVariance 0xFFFF, timeSource internal oscillator (0xA0),
timeTraceable and frequencyTraceable clear. Unlike ptp4l, it already sends
currentUtcOffset 37 with currentUtcOffsetValid set, so a Windows client
that sees Announce before satpulsed's first update is not 37 s off.
Behaviour when satpulsed stops or crashes is the same as with ptp4l.

The current settings are held in an `atomic.Pointer`, written by the
management goroutine and read by the Announce goroutine.

## Sockets and hardware timestamping

All sockets are ordinary kernel UDP sockets (`SOCK_DGRAM`), as in linuxptp
and Meta's ptp4u; there are no raw or packet sockets.

### `time/lib/sockts`

All use of `golang.org/x/sys/unix` for packet timestamping is in a new
Linux-only library package, `time/lib/sockts`, in the way that `time/phc`
encapsulates the PHC. `time/app/ptpd` does not import x/sys/unix. The
package is about hardware-timestamped UDP sockets, not PTP: it is the same
kernel mechanism chrony uses for NTP hardware timestamping. The PTP
specifics (ports, multicast group, receive filter) are arguments. Timestamps
are returned as `ptime.Time`, as `phc.ReadExtts` does.

Roughly:

```go
// EnableHW enables hardware packet timestamping on an interface
// (SIOCSHWTSTAMP), trying each receive filter in turn.
func EnableHW(ifname string, rxFilters ...RxFilter) error

// RxConn receives datagrams with their hardware RX timestamps.
func ListenRx(ifname string, group netip.Addr, port int) (*RxConn, error)
func (c *RxConn) Read(b []byte) (n int, ts ptime.Time, from netip.AddrPort, err error)

// TxConn sends datagrams and returns their hardware TX timestamps.
func DialTx(ifname string, dst netip.AddrPort) (*TxConn, error)
func (c *TxConn) WriteTimestamped(b []byte, timeout time.Duration) (ptime.Time, error)

// DialMulticast returns a plain UDP socket for multicast sends on ifname.
func DialMulticast(ifname string, dst netip.AddrPort) (*net.UDPConn, error)
```

ptpd calls `EnableHW` with HWTSTAMP_FILTER_PTP_V2_EVENT then
HWTSTAMP_FILTER_PTP_V2_L4_EVENT, and HWTSTAMP_FILTER_ALL is accepted as the
result: the same sequence as linuxptp 3.1.1 `hwts_init` for UDP. tx_type is
HWTSTAMP_TX_ON. It needs CAP_NET_ADMIN.

Three sockets:

1. **Event receive socket**, bound to port 319 with `SO_BINDTODEVICE`,
   joined to 224.0.1.129 on the interface, with `SO_TIMESTAMPING_NEW` (RX
   hardware, raw hardware). It is a `net.UDPConn` created through
   `net.ListenConfig.Control`; `ReadMsgUDP` returns the
   `SCM_TIMESTAMPING_NEW` control message with the RX timestamp. Nothing is
   ever sent on it, so it has no error queue traffic.
2. **Sync transmit socket**, with `SO_TIMESTAMPING_NEW` (TX hardware, raw
   hardware, `OPT_TSONLY`) and `IP_MULTICAST_IF`, `IP_MULTICAST_LOOP` off.
   This one is a plain file descriptor from `unix.Socket`, used by the Sync
   goroutine alone: `sendto`, then `unix.Ppoll` for `POLLERR` with
   txTimestampTimeout, then `recvmsg` with `MSG_ERRQUEUE`. This is what
   ptp4u does. It is not a `net.UDPConn` because Go's netpoller treats a
   wakeup that is only `EPOLLERR` as an error (`netpollcheckerr` returns
   `pollErrNotPollable`), so waiting for the error queue through the
   netpoller does not work.
3. **General socket**, port 320, `net.UDPConn`, `IP_MULTICAST_IF`,
   `IP_MULTICAST_LOOP` off. Used concurrently for Follow_Up, Delay_Resp
   and Announce; concurrent writes on a `net.UDPConn` are safe.

`SO_TIMESTAMPING_NEW` gives a 64-bit-seconds timespec, which matters for
the 32-bit arm build.

### Open question: Sync source port

linuxptp uses one event socket for both directions, so its Sync leaves from
UDP source port 319. With a separate transmit socket, Sync leaves from an
ephemeral port unless that socket also binds 319 with `SO_REUSEPORT`, in
which case it must not receive the multicast Delay_Req
(`IP_MULTICAST_ALL` off and no group membership). Try the ephemeral port
first against ptp4l and the Windows client; switch to binding 319 only if a
client needs it.

## Goroutines

- **receiver**: reads the event receive socket; for each Delay_Req, builds
  and sends the Delay_Resp on the general socket.
- **sync**: ticker; Sync, wait for TX timestamp, Follow_Up.
- **announce**: ticker; Announce.
- **management**: reads the unixgram socket and replies.

The receiver does very little work per packet, so one goroutine is enough
to start with. If it becomes a bottleneck, the next step is N receive
sockets on port 319 with `SO_REUSEPORT`, each with its own goroutine, as
ptp4u does.

Shutdown on SIGINT/SIGTERM closes the sockets; the sync goroutine's
`Ppoll` timeout bounds how long it takes to notice.

## Configuration

TOML, loaded with go-toml/v2 and `DisallowUnknownFields()` as in
`time/app/daemon/config.go`. Default path `/etc/satpulseptpd.toml`.

| Key | Default | Notes |
|-----|---------|-------|
| interface | (required) | |
| udsAddress | `/var/run/ptp4l` | ptp4l's default, the path satpulse's docs and sample config use |
| ptpMinorVersion | hardware-dependent | see below |
| domainNumber | 0 | |
| majorSdoId | 0 | transportSpecific |
| minorSdoId | 0 | |
| priority1 | 128 | |
| priority2 | 128 | |
| clockIdentity | from MAC | EUI-48 MAC a:b:c:d:e:f gives a:b:c:FF:FE:d:e:f, as linuxptp |
| logSyncInterval | 0 | |
| logAnnounceInterval | 1 | |
| logMinDelayReqInterval | 0 | |
| txTimestampTimeout | hardware-dependent | ptp4l's `tx_timestamp_timeout`; see below |
| ingressLatency | 0 | ns |
| egressLatency | 0 | ns |

The other numeric defaults are the same in ptp4l 3.1.1 and 4.4. There is
no utcOffset option.

### Hardware-dependent defaults

satpulse already identifies the CM4/CM5 from the interface:
`phc.IfDriverFlags` looks at the ethtool driver name and, for `bcmgenet`
(CM4) and `macb` (CM5), at the PHY ID in
`/sys/class/net/<if>/phydev/phy_id`, returning `cm4Flags` for the
BCM54210 PHY. Two new `DriverFlags` bits record what the PTP server needs
to know, set in `cm4Flags`:

- a flag that the packet timestamper does not timestamp PTPv2.1
- a flag that TX timestamps are slow (read over MDIO)

With them, when the option is not set in the config:

- `ptpMinorVersion` is 0 if the no-PTPv2.1 flag is set, otherwise 1.
- `txTimestampTimeout` is 100 ms if the slow-TX-timestamp flag is set
  (the value the PHC setup page gives for the CM4/CM5), otherwise 10 ms
  (ptp4l 4.x's default; 3.1.1's is 1 ms).

Only hardware known not to handle PTPv2.1 gets 0; anything else is assumed
to handle it. The startup log reports the chosen values and why.

A consequence is that with an Intel NIC the default is 1, so a server with
Windows clients must set `ptpMinorVersion = 0` explicitly.

The wait for a TX timestamp ends as soon as it arrives, so a long timeout
costs nothing unless a timestamp is dropped. It must be shorter than the
Sync interval; config validation rejects a timeout that is not.

## Command, packaging and docs

- `cmd/satpulseptpd` (`//go:build linux`) with flags matching satpulsed
  where they apply: `-f/--config-file`, `-v/--verbose`,
  `-s/--systemd-log`, `-w/--wait`, `-V/--version`, `-h/--help`. `--wait`
  uses `time/lib/ifwait` the same way satpulsed does. `--systemd-log`
  needs `SdHandler`, which is in `time/app/daemon`; moving it out is #470.
  Until that lands, satpulseptpd has no `--systemd-log`.
- `time/app/ptpd` holds the daemon; `cmd/satpulseptpd` is a thin main.
- The Linux `Makefile` builds `./cmd/...`, so it picks the command up.
  `Makefile.unix` and the `windows_amd64` target list their commands
  explicitly and do not get it.
- systemd unit `configs/satpulseptpd.service` with CAP_NET_ADMIN and
  CAP_NET_BIND_SERVICE, ordered after the satpulse unit; deb/rpm packaging.
- Man page `docs/man/satpulseptpd.8.md`, a howto section, entries in
  `docs/internals/packages.md` for `time/lib/sockts` and `time/app/ptpd`,
  and a NEWS entry.

## Testing

- `time/lib/ptp`: marshal/unmarshal round trips against byte strings for
  each message type and both minor versions.
- `time/app/ptpd`: building Delay_Resp from Delay_Req (copied fields,
  latency adjustment); Announce from settings; the management handler (SET,
  GET, unknown ID) through `pmc` with an in-memory transport. Ticker-driven
  behaviour, if tested, runs in a `testing/synctest` bubble with sockets
  behind a small interface.
- Hardware: an Intel NIC (i210 or i226) and a CM4/CM5 as server, with
  ptp4l 3.1.1, ptp4l 4.x and Windows as clients, satpulsed driving the
  settings.

## Phasing

1. `time/lib/ptp` refactor (done).
2. Message types, `Timestamp` and `ptpMinorVersion` header handling in
   `time/lib/ptp`; accepting an empty GET in `pmc`.
3. `time/lib/sockts`.
4. `time/app/ptpd` + `cmd/satpulseptpd`: the four goroutines, the
   management handler, config with hardware-dependent defaults.
5. Packaging, systemd unit, docs.
