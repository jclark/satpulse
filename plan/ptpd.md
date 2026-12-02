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
- Flag bits in the first octet of `flagField` (high byte of the big-endian
  `uint16` `Header.FlagField`): twoStepFlag (`0x0200`, bit 1 of octet 0),
  unicastFlag (`0x0400`, bit 2 of octet 0). The second octet (low byte) is
  the existing `TimeFlags`.
- Signed `logMessageInterval` values are encoded as two's complement in the
  `uint8` `Header.LogMessageInterval` field.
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
  `process_delay_req`. Accept Delay_Req packets with
  `len(data) >= int(MessageLength) && MessageLength >= 44` (allowing
  trailing TLVs), and ignore Delay_Req with a different domainNumber,
  majorSdoId or minorSdoId.
- **Announce** to 224.0.1.129:320 every 2^logAnnounceInterval s, with its
  own sequenceId counter, originTimestamp zero, and
  logMessageInterval = logAnnounceInterval. clockQuality, timeSource and the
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

satpulseptpd listens on a unixgram socket at `ptp.server.udsAddress`. Before
binding, if the path already exists as a socket, probe it with a unixgram
`connect` and remove it only on `ECONNREFUSED` (so starting a second instance
does not unlink an active daemon's socket). It handles management messages
using `time/lib/pmc`:

- SET GRANDMASTER_SETTINGS_NP: store the settings, reply with a RESPONSE
  carrying the stored value. The currentUtcOffset, currentUtcOffsetValid,
  leap59 and leap61 fields are not taken from the SET: the stored value
  has 37, valid, and no leap, so a GET shows what Announce sends. (ptpgm
  does not inspect the value in the response.)
- GET GRANDMASTER_SETTINGS_NP: reply with the current value.
- RESPONSE or ACKNOWLEDGE: ignore (avoid reply loops).
- anything else: reply with a MANAGEMENT_ERROR_STATUS (NO_SUCH_ID).

Replies go to the sender's address with action RESPONSE, the request's
sequenceId, and targetPortIdentity = the request's sourcePortIdentity;
`pmc.Client.Recv` checks the sequenceId, target port number and action.
This needs the server side of `pmc`, which is small:
`pmc.UnmarshalMgmtPrefix` decodes the prefix and management ID without the
dataField, and `NewMgmtResponseMsg` and `NewMgmtErrorResponseMsg` build the
replies. The handler dispatches on the action and management ID, and fully
unmarshals only a SET of GRANDMASTER_SETTINGS_NP. A GET's dataField is
ignored: linuxptp's pmc fills it with zeros of the dataset's size
(`pmc_tlv_datalen`) unless given `-z`, while other clients send none. A
COMMAND of GRANDMASTER_SETTINGS_NP gets NOT_SUPPORTED.

Both daemons read `ptp.server.udsAddress` from the shared `satpulse.toml`
(see Configuration). linuxptp's `pmc` works against it, with or without
`-z`, and so does `satpulsetool pmc` when `/var/run/ptp4l` is used.

Until the first SET, satpulseptpd advertises what ptp4l does with the
`configs/ptp4l.conf` SatPulse ships: clockClass 52, clockAccuracy 0xFE,
offsetScaledLogVariance 0xFFFF, timeSource internal oscillator (0xA0),
ptpTimescale set, and timeTraceable and frequencyTraceable clear. Unlike
ptp4l, it already sends currentUtcOffset 37 with currentUtcOffsetValid set,
so a Windows client that sees Announce before satpulsed's first update is
not 37 s off. Behaviour when satpulsed stops or crashes is the same as with
ptp4l.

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
func (c *TxConn) WriteTimestamped(ctx context.Context, b []byte, timeout time.Duration) (ptime.Time, error)

// DialMulticast returns a plain UDP socket for multicast sends on ifname.
func DialMulticast(ifname string, dst netip.AddrPort) (*net.UDPConn, error)
```

ptpd calls `EnableHW` with HWTSTAMP_FILTER_PTP_V2_EVENT then
HWTSTAMP_FILTER_PTP_V2_L4_EVENT, and HWTSTAMP_FILTER_ALL is accepted as the
result: the same sequence as linuxptp 3.1.1 `hwts_init` for UDP. tx_type is
HWTSTAMP_TX_ON. It needs CAP_NET_ADMIN.

Three sockets:

1. **Event receive socket**, bound to port 319 (without `SO_REUSEADDR`, so
   that the bind fails if ptp4l is already running) with `SO_BINDTODEVICE`,
   `IP_MULTICAST_ALL` off, joined to 224.0.1.129 on the interface, with
   `SO_TIMESTAMPING_NEW` (RX hardware, raw hardware). It is a `net.UDPConn`
   created through `net.ListenConfig.Control`; `ReadMsgUDP` returns the
   `SO_TIMESTAMPING_NEW` control message with the RX timestamp. Packets with
   a zero raw hardware timestamp (`ts[2]`) are ignored/dropped. Nothing is
   ever sent on it, so it has no error queue traffic.
2. **Sync transmit socket**, with `SO_TIMESTAMPING_NEW` (TX hardware, raw
   hardware, `OPT_TSONLY`, `OPT_ID`) and `IP_MULTICAST_IF`,
   `IP_MULTICAST_LOOP` off. This one is a plain file descriptor from
   `unix.Socket`, used by the Sync goroutine alone: drain any stale
   `MSG_ERRQUEUE` entries, `sendto`, then `unix.Ppoll` for `POLLERR` with
   txTimestampTimeout (alongside an internal wakeup pipe/`eventfd` for
   cancellation), then `recvmsg` with `MSG_ERRQUEUE`. Verify
   `ee.Origin == unix.SO_EE_ORIGIN_TIMESTAMPING`, match `ee.Data` against the
   socket's TX counter so a late timestamp from a previously timed-out Sync
   cannot be paired with the next Follow_Up, and check that `ts[2]` is
   non-zero. This is what ptp4u does. It is not a `net.UDPConn` because Go's
   netpoller treats a wakeup that is only `EPOLLERR` as an error
   (`netpollcheckerr` returns `pollErrNotPollable`), so waiting for the error
   queue through the netpoller does not work.
3. **General socket**, destination port 320, `net.UDPConn`,
   `IP_MULTICAST_IF`, `IP_MULTICAST_LOOP` off, bound to local port 320 as
   ptp4l's is, with `SO_BINDTODEVICE` and without `SO_REUSEADDR`. Used
   concurrently for Follow_Up, Delay_Resp and Announce; concurrent writes on
   a `net.UDPConn` are safe.

`SO_TIMESTAMPING_NEW` gives a 64-bit-seconds `__kernel_timespec`, which
matters for the 32-bit arm build. Note that `golang.org/x/sys/unix` defines
`unix.SO_TIMESTAMPING_NEW` (no `SCM_TIMESTAMPING_NEW` alias) and its
`unix.ScmTimestamping` uses 32-bit `unix.Timespec` on `arm`, so `sockts`
must decode the 48-byte `[3]struct{ Sec, Nsec int64 }` payload directly.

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

Transient send/timestamp errors are logged with rate limiting rather than
terminating the daemon.

### Carrier

The receiver, sync and announce goroutines run only while the interface
has carrier, watched with `time/lib/ifwait` as satpulsed does. satpulseptpd
waits for carrier at startup; when carrier is lost it stops them and closes
the sockets; when it returns it runs `EnableHW` and opens the sockets again,
since the PHY may not keep its timestamping state without carrier. An error
setting up the first time is fatal; after that it is logged and retried.
The management goroutine and the stored settings live for the whole run:
the CM4/CM5 PHC does not keep good time without carrier, and satpulsed
reports that by sending NoSync settings (clockClass 52) when it sees
carrier loss and InSync only once it has relocked, so clients see a
degraded clock after the link returns until then. Tested on valdeon (CM5)
by changing the advertised link modes, which drops carrier with the
interface still up.

Shutdown on SIGINT/SIGTERM cancels the daemon context and closes the
`net.UDPConn` / unixgram sockets. On `TxConn`, cancellation signals the
wakeup fd in `Ppoll` so the sync goroutine exits immediately and closes its
own raw fd (avoiding the Linux close-while-polling fd-reuse race).

## Configuration

satpulseptpd shares `satpulse.toml` with satpulsed (loaded with go-toml/v2,
using `-f/--config-file` or `SATPULSE_CONFIG_FILE`, as in
`time/app/daemon/config.go`).

Keys follow IEEE 1588-2019's split between clock-level (`defaultDS`, in
`[ptp]`) and port/server-level (`portDS`, `timestampCorrectionPortDS`, and
daemon settings, in `[ptp.server]`):

| Table | Key | Default | Notes |
|-------|-----|---------|-------|
| `[phc]` | `interface` | (required) | same NIC whose PHC satpulsed disciplines |
| `[ptp]` | `domainNumber` | 0 | existing (`defaultDS`) |
| `[ptp]` | `majorSdoId` | 0 | existing (`defaultDS`, transportSpecific) |
| `[ptp]` | `minorSdoId` | 0 | existing (`defaultDS`) |
| `[ptp]` | `priority1` | 128 | `defaultDS` |
| `[ptp]` | `priority2` | 128 | `defaultDS` |
| `[ptp]` | `clockIdentity` | from MAC | `defaultDS`; linuxptp's text format (`001122.fffe.334455`); EUI-48 MAC a:b:c:d:e:f gives a:b:c:FF:FE:d:e:f, as linuxptp |
| `[ptp.server]` | `udsAddress` | (required) | socket on which satpulseptpd receives satpulsed's updates (e.g. `"/var/run/ptp4l"`) |
| `[ptp.server]` | `ptpMinorVersion` | hardware-dependent | `portDS`; see below |
| `[ptp.server]` | `logSyncInterval` | 0 | `portDS` |
| `[ptp.server]` | `logAnnounceInterval` | 1 | `portDS` |
| `[ptp.server]` | `logMinDelayReqInterval` | 0 | `portDS` |
| `[ptp.server]` | `txTimestampTimeout` | hardware-dependent | seconds (`float64`); see below |
| `[ptp.server]` | `ingressLatency` | 0 | nanoseconds (`int64`, `timestampCorrectionPortDS`) |
| `[ptp.server]` | `egressLatency` | 0 | nanoseconds (`int64`, `timestampCorrectionPortDS`) |
| `[log]` | `verbose` | false | existing |

The other numeric defaults are the same in ptp4l 3.1.1 and 4.4. There is
no utcOffset option. All TOML time units follow SatPulse conventions:
seconds (`float64`) for timeouts, nanoseconds (`int64`) for hardware
latencies.

- satpulsed sends `GRANDMASTER_SETTINGS_NP` to a non-empty
  `ptp.server.udsAddress`, as it does to `ptp.ptp4l.udsAddress`.
  satpulseptpd receives on it and exits with a config error if it is
  omitted. Nothing in `satpulse.toml` says whether satpulseptpd runs: that
  is controlled by whether its systemd unit is enabled. The key is
  satpulseptpd's own, in `[ptp.server]`, rather than one shared with ptp4l,
  so that the two daemons can later communicate some other way.
  Setting both `ptp.ptp4l.udsAddress` and `ptp.server.udsAddress` is
  rejected during validation, as is setting
  server-only `[ptp]` keys (`priority1`, `priority2`, `clockIdentity`)
  when `ptp.ptp4l` is used.
- The `[ptp]` table has one definition, `ptpd.PTPConfig` in
  `time/app/ptpd`, which satpulsed imports for its `PTP` field, along with
  its validation, `NewClient` and `ClockQuality`.
- satpulseptpd decodes `[ptp]` strictly into the same type, decodes only the
  keys it uses from `[phc]` and `[log]`, and ignores the other tables
  (`[serial]`, `[gps]`, `[ntp]`, `[[http]]`, etc.), so it does not pull in
  satpulsed's dependencies.
- satpulseptpd takes the same `-f` list as satpulsed and uses the first file
  that exists. Its systemd unit is `satpulseptpd.service`, passing
  `-f /etc/satpulse.toml`.

### Hardware-dependent defaults

satpulse already identifies the CM4/CM5 from the interface:
`phc.IfDriverFlags` looks at the ethtool driver name and, for `bcmgenet`
(CM4) and `macb` (CM5), at the PHY ID in
`/sys/class/net/<if>/phydev/phy_id`, returning `cm4Flags` for the
BCM54210 PHY. Two new `DriverFlags` bits record what the PTP server needs
to know, set in `cm4Flags` (inserted before `DriverEdges` in
`time/phc/types.go` so the `iota` bitmask stays contiguous):

- a flag that the packet timestamper does not timestamp PTPv2.1
- a flag that TX timestamps are slow (read over MDIO)

With them, when the option is not set in the config:

- `ptpMinorVersion` is 0 if the no-PTPv2.1 flag is set, otherwise 1.
- `txTimestampTimeout` is 0.1 s (100 ms) if the slow-TX-timestamp flag is
  set (the value the PHC setup page gives for the CM4/CM5), otherwise 0.01 s
  (10 ms, ptp4l 4.x's default; 3.1.1's is 1 ms).

Only hardware known not to handle PTPv2.1 gets 0; anything else is assumed
to handle it. The startup log reports the chosen values and why.

A consequence is that with an Intel NIC the default is 1, so a server with
Windows clients must set `ptpMinorVersion = 0` explicitly.

The wait for a TX timestamp ends as soon as it arrives, so a long timeout
costs nothing unless a timestamp is dropped. It must be positive and
shorter than the Sync interval; config validation rejects a timeout that is
not.

## Command, packaging and docs

- `cmd/satpulseptpd` (`//go:build linux`) with flags matching satpulsed
  where they apply: `-f/--config-file`, `-v/--verbose`,
  `-s/--systemd-log`, `-w/--wait`, `-V/--version`, `-h/--help`. `--wait`
  waits for the interface to exist, as satpulsed's does; carrier is waited
  for whether or not it is given (see Carrier). `--systemd-log`
  needs `SdHandler`, which is in `time/app/daemon`; moving it out is #470.
  Until that lands, satpulseptpd has no `--systemd-log`.
- `time/app/ptpd` holds the daemon; `cmd/satpulseptpd` is a thin main.
  Keep `time/app/ptpd`'s config, packet, management and unit-test code free
  of `//go:build linux` (confining `time/lib/sockts` and `ifwait` wiring to
  `*_linux.go`), so `satpulsed` continues building on Windows and macOS when
  importing `ptpd`'s config struct and unit tests run on all platforms.
- The Linux `Makefile` builds `./cmd/...`, so it picks the command up.
  `Makefile.unix` and the `windows_amd64` target list their commands
  explicitly and do not get it.
- systemd unit `configs/satpulseptpd.service` passing
  `--wait -f /etc/satpulse.toml`, ordered `After=network-online.target` /
  `Wants=network-online.target` (matching `configs/ptp4l.service`;
  satpulsed already retries the management socket), with
  `CAP_NET_ADMIN`, `CAP_NET_BIND_SERVICE`, `RestartPreventExitStatus=64 77 78`,
  and hardening options matching `configs/satpulse@.service`; `Makefile`
  `install`/`uninstall`/`MAN_PAGES` and deb/rpm packaging.
- Update `configs/satpulse.toml`, `configs/config-schema.json`, and
  `docs/man/satpulse.toml.5.md` for the new `[ptp]` and `[ptp.server]` keys;
  add man page `docs/man/satpulseptpd.8.md`, a howto section, entries in
  `docs/internals/packages.md` for `time/lib/sockts` and `time/app/ptpd`,
  and a NEWS entry.

## Testing

- `time/lib/ptp`: marshal/unmarshal round trips against byte strings for
  each message type and both minor versions.
- `time/app/ptpd`: building Delay_Resp from Delay_Req (copied fields,
  latency adjustment); Announce from settings; the management handler (SET,
  GET with and without a dataField, unknown ID) by calling the handler with
  requests built by `pmc`; config loading and validation (both
  `satpulseptpd` and `satpulsed`). Ticker-driven
  behaviour, if tested, runs in a `testing/synctest` bubble with sockets
  behind a small interface.
- Hardware: an Intel NIC (i210 or i226) and a CM4/CM5 as server, with
  ptp4l 3.1.1, ptp4l 4.x and Windows as clients, satpulsed driving the
  settings.

## Phasing

1. `time/lib/ptp` refactor (done).
2. Message types, `Timestamp` and `ptpMinorVersion` header handling in
   `time/lib/ptp`; the server side of `pmc` (prefix decoding, responses).
3. `time/lib/sockts`.
4. `time/app/ptpd` + `cmd/satpulseptpd` + `time/app/daemon` config wiring:
   the four goroutines, the management handler, shared `satpulse.toml`
   config with hardware-dependent defaults.
5. Packaging, systemd unit, schema, docs.
