# Minimal PTP server

Add a PTP server mode to satpulsed: a minimal PTP grandmaster that can
replace ptp4l for the common SatPulse setup, in which satpulsed disciplines
the PHC from GNSS and a PTP server distributes that time over the network
using the NIC's hardware timestamps. The server is satpulsed run with
`-p`/`--ptp-server`, as a separate process under its own systemd unit.

The server is a hardened, network-facing front end for satpulsed, built to
work with satpulsed and nothing else. It runs in its own process so that
the part exposed to packets from any host on the LAN has none of
satpulsed's privileges (`satpulse-ptp.service` has only `CAP_NET_ADMIN` and
`CAP_NET_BIND_SERVICE`; `satpulse@.service` has `CAP_SYS_TIME` and
`CAP_DAC_OVERRIDE`). satpulsed tells it the state of its time source over a
channel of their own (see Timing metadata channel), not over PTP
management, which satpulsed keeps for ptp4l: each kind of PTP server has
its own path. What makes the server worth having over ptp4l is that it can
be integrated with satpulsed: its status, including which PTP clients it
serves, can appear in satpulsed's dashboard and Prometheus metrics.

One motivation is interoperability with the Windows PTP client, which needs
PTPv2.0 headers (`docs/howtos/ptp-windows.md` says to use LinuxPTP 3.1.1
because 4.x does not interoperate).

The work also adds `satpulsetool ptp`, a PTP troubleshooting tool built on
the same libraries, which exercises them on real NICs before the server
exists.

The code was first written as one branch, `ptpd` (PR 576), in which the
server was driven by PTP management. That branch is now split into the
phases below (see Phasing); it carries phase 4.

## Scope

The server is deliberately minimal:

- server only: no client, no BMCA; it is always master
- end-to-end delay mechanism, two-step
- UDP over IPv4, multicast only (224.0.1.129, event port 319, general port 320)
- hardware timestamping only
- one network interface
- no leap seconds: the UTC offset is fixed at 37 s (#502)
- no PTP management
- Linux only (satpulsed itself still builds on other platforms)

Not in scope: unicast or hybrid E2E (unicast Delay_Resp), P2P, one-step,
IPv6, L2 transport, multiple interfaces, software timestamps,
receive-worker fan-out with `SO_REUSEPORT`, BPF filtering.

With `ptpMinorVersion = 1`, `initialListen = true` and
`clockIdentityVersion = 1`, the server conforms to the Delay
Request-Response Default PTP Profile of IEEE 1588-2019;
`docs/setup/ptpd.md` states this for users.

## Prerequisite: `time/lib/ptpmsg` and `ptpgm` renames (PR 577)

A pure refactor with no behaviour change, landing as its own PR before any
other phase.

The IEEE 1588 types that are not specific to management messages move from
`time/lib/pmc` to a new package `time/lib/ptpmsg`, and callers import them
from there directly (no forwarding aliases in `pmc`):

- from `pmc/datatypes.go`: `ClockIdentity`, `PortIdentity`, `ClockQuality`,
  `ClockClass*`, `ClockAccuracy` and its constants, `TimeInterval`,
  `DurationToClockAccuracy`, `AdevToOffsetScaledLogVariance`,
  `OffsetScaledLogVarianceUnknown` (with their tests)
- from `pmc/msg.go`: `Header`, `MessageType`, `Control`
- from `pmc/mid.go`: `TimeFlags` and `TimeSource` with their constants

`pmc.MgmtMsgPrefix` embeds `ptpmsg.Header`. The package is named `ptpmsg`,
not `ptp`, so that `time/lib/ptp` can hold the protocol itself (see
Package structure).

In `time/internal/ptpgm`, the types that track and send the grandmaster
settings are renamed so that they no longer read as the grandmaster itself:
`Grandmaster` becomes `Updater` (`NewGrandmaster` becomes `NewUpdater`),
`GrandmasterProps` becomes `Props`, and `GrandmasterUpdateRequest` becomes
`UpdateRequest`. `Config`, `SyncState` and `PTP4LWorker`, which names the
update protocol, keep their names. This makes room for the grandmaster
implementation in `ptpgm`.

## Package structure

| Package | Layer | Role |
|---------|-------|------|
| `time/lib/ptpmsg` | library | data types, header, message structs |
| `time/lib/pmc` | library | management messages and client, for the ptp4l path |
| `time/lib/sockts` | library (Linux) | primitives for hardware-timestamped UDP sockets |
| `time/lib/ptp` | library | `TimingMetadata`; `Instance`, the protocol core |
| `time/internal/txts` | application | sending datagrams and reporting their TX timestamps |
| `time/internal/ptpgm` | application | `Updater`, `PTP4LWorker` and the timing metadata sender (satpulsed's side); `InstanceWorker` and its components, which run an `Instance` |
| `time/phc` | domain | driver flags for the CM4/CM5 limitations |
| `time/app/ptpcmd` | command | `satpulsetool ptp` |
| `time/app/daemon` | command | `--ptp-server`, configuration, carrier watching and socket setup |

There is no separate binary for the server. `satpulsetool ptp` is in
`time/app` rather than the top-level `internal`, because it uses
`time/internal/txts`; `time/app/serialcmd` is the precedent.

## Additions to `time/lib/ptpmsg`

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
- Message structs, with marshalling and unmarshalling: Sync and Delay_Req
  (header + originTimestamp, 44 bytes), Follow_Up (header +
  preciseOriginTimestamp, 44 bytes), Delay_Resp (header + receiveTimestamp
  + requestingPortIdentity, 54 bytes), Announce (header + originTimestamp,
  currentUtcOffset, reserved, grandmasterPriority1, grandmasterClockQuality,
  grandmasterPriority2, grandmasterIdentity, stepsRemoved, timeSource, 64
  bytes). The peer delay messages and Signaling, which `satpulsetool ptp`
  also shows, are decoded as far as their header and fixed fields.
  Management messages are decoded by `time/lib/pmc`.
- `ClockIdentityFromNUI`: a clockIdentity from a MAC address as IEEE
  1588-2019 7.5.2.2.2.2 specifies (the 6 octets of an NUI-48 followed by 2
  octets chosen by the implementer; an NUI-64 as it is), alongside the
  existing 1588-2008 `ClockIdentityFromMAC`.
- JSON tags on `ClockQuality` with the standard's member names
  (`clockClass`, `clockAccuracy`, `offsetScaledLogVariance`), for
  `TimingMetadata`.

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
  Follow_Up share one sequenceId counter. A Sync that is built but not
  sent gives its sequenceId back to the next one, so the Syncs sent are
  numbered consecutively (7.3.7). A Sync is skipped while the previous
  Sync's Follow_Up has not yet been written (9.5.10).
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
  trailing TLVs). Ignore a Delay_Req with a different domainNumber,
  majorSdoId or minorSdoId, one from the server's own port identity
  (9.5.2.2), and one with the unicastFlag set, since a port that cannot
  reply by unicast must ignore a unicast Delay_Req (16.9.1).
- **Announce** to 224.0.1.129:320 every 2^logAnnounceInterval s, with its
  own sequenceId counter, originTimestamp zero, and
  logMessageInterval = logAnnounceInterval. clockQuality, timeSource and the
  timeTraceable and frequencyTraceable flags come from the current timing
  metadata. Everything else is fixed: currentUtcOffset is always 37 and
  currentUtcOffsetValid always set, since the offset can no longer change;
  leap59 and leap61 are never set; ptpTimescale is always set, since the
  PHC that satpulsed disciplines is on TAI. grandmasterPriority1/2 come
  from config; grandmasterIdentity = own clockIdentity; stepsRemoved 0. An
  Announce that cannot be queued gives its sequenceId back.

ingressLatency and egressLatency (ns, default 0) follow ptp4l's options of
the same name: egressLatency is added to TX timestamps, ingressLatency is
subtracted from RX timestamps. They are needed for PHYs such as the CM4/CM5
BCM54210PE.

## Timing metadata channel

satpulsed tells the server the state of its time source over a Unix stream
socket of their own. Each line is a JSON `ptp.TimingMetadata`:

```go
// TimingMetadata holds the values of a grandmaster's data sets that
// depend on the state of its time source (IEEE 1588-2019 7.6.6): the
// timing metadata that the time source provides.
type TimingMetadata struct {
	ClockQuality       ptpmsg.ClockQuality `json:"clockQuality"`
	TimeTraceable      bool                `json:"timeTraceable"`
	FrequencyTraceable bool                `json:"frequencyTraceable"`
	TimeSource         ptpmsg.TimeSource   `json:"timeSource"`
}
```

```json
{"clockQuality":{"clockClass":6,"clockAccuracy":33,"offsetScaledLogVariance":20061},"timeTraceable":true,"frequencyTraceable":true,"timeSource":32}
```

The names are the standard's: defaultDS.clockQuality (8.2.1.3.1) and the
timePropertiesDS members (8.2.4). The standard has no term for exactly
this set; "timing metadata" is its phrase in 7.6.6 for what a time source
supplies. The rest of timePropertiesDS is not in the message, because the
server fixes it (see Messages sent).

The semantics are PTP's, not satpulsed's, so that another PTP server can
implement the receiving end:

- The server listens; satpulsed connects. The server accepts one
  connection at a time and refuses another while one is open.
- satpulsed sends the complete metadata on connecting and again on every
  change. Each line replaces the last.
- When the connection closes, the time source has gone: the server
  advertises clockClass 52 with clockAccuracy and offsetScaledLogVariance
  unknown and timeTraceable and frequencyTraceable FALSE, if it was
  advertising a traceable clock, as satpulsed itself does on losing sync.
  This covers satpulsed crashing, which with ptp4l leaves clockClass 6
  advertised.
- A line that does not decode strictly, or is too long, closes the
  connection.
- Until the first metadata arrives, the server advertises clockClass 248,
  clockAccuracy 0xFE, offsetScaledLogVariance 0xFFFF, timeSource internal
  oscillator (0xA0), and timeTraceable and frequencyTraceable FALSE: the
  values of a clock with no traceability.
- satpulsed retries the connection every few seconds, so either process can
  start first.

The socket is at `ptp.server.socketPath`, which both processes read from
the shared `satpulse.toml`, so another PTP server implementing the channel
can listen wherever it likes. satpulsed compiles in no path: the key has
no default and is required in server mode. The shipped `satpulse.toml`
suggests a path in the directory that systemd creates and removes with the
server's unit (`RuntimeDirectory=`), with access for administrators only.
Before listening, the server checks what is at the path: if it is a
socket that refuses a connection, it is stale and is removed; if another
server accepts the connection, or the path is anything else, the server
refuses to start. Since the PTP ports are bound with `SO_REUSEADDR`, this
is what stops a second server with the same configuration taking the
socket from the first.

satpulsed's lines to the server are bare `TimingMetadata`, with no
handshake. Server status reporting (phase 5) adds messages the other way,
which a server is free not to send, so a server that uses the channel
only one way stays valid.

How this avoids the edge cases of PTP management:

- A restarted server gets the metadata at once, since satpulsed resends it
  on connecting (#456).
- No confirmations, retries, timeouts or one request at a time: while
  connected a write is delivered, and reconnecting resends everything. The
  `Updater`'s last-attempt and retry logic is not needed on this path.
- The update satpulsed sends as it shuts down is not needed: closing the
  connection does it.
- No symlink handling and no path shared with ptp4l.
- No domain, sdoId or target clockIdentity matching, no TLV parsing, no
  error replies and no fields to override: the message carries only what
  the server takes from satpulsed.

satpulsed's sending end is a second update path in `ptpgm`, next to
`PTP4LWorker`, taking the same `UpdateRequest`s from the `Updater`. It
confirms each request as soon as it receives it, whether or not it is
connected, since the `Updater` holds back newer updates, and waits in
`Close`, while a request is unconfirmed. It keeps the latest metadata,
converted from `Props`, and sends it on connecting and whenever it
changes. A short page documents the protocol for other implementations.

## The protocol core: `ptp.Instance`

`time/lib/ptp` provides `Instance`: the PTP Instance for the case this plan
implements, with all the restrictions listed in Scope. It is a pure
protocol core and meets the library layer's constraints: no goroutines and
no logging. It also does no I/O and never reads the clock. A caller drives
it with events and performs the sends it returns, as gpsprot's
`ConfigDirector` and phcsync's `Controller` are driven. One goroutine owns
it; it does no locking.

It holds the configuration, the timing metadata, the Sync and Announce
sequenceIds, the Sync awaiting its TX timestamp, the times the next Sync
and Announce are due, and whether the port is still in LISTENING. Its
configuration holds protocol settings only: how long the hardware may take
to deliver a TX timestamp is not the Instance's concern. Roughly:

```go
// Config holds the settings an Instance runs with, after
// hardware-dependent defaults have been applied.
type Config struct {
	ClockIdentity          ptpmsg.ClockIdentity
	DomainNumber           uint8
	MajorSdoID             uint8
	MinorSdoID             uint8
	Priority1              uint8
	Priority2              uint8
	PTPMinorVersion        uint8
	LogSyncInterval        int8
	LogAnnounceInterval    int8
	LogMinDelayReqInterval int8
	IngressLatency         time.Duration
	EgressLatency          time.Duration
	InitialListen          bool
	AnnounceReceiptTimeout uint8
}

func NewInstance(cfg Config) *Instance

// Output is what the caller must send after an event.
type Output struct {
	Sync     []byte   // if non-nil, send on the event port and report what happened to it
	SyncSeq  uint16   // sequenceId of Sync
	FollowUp []byte   // send on the general port, before the next Sync
	Announce []byte   // send on the general port, or report AnnounceNotSent
	General  [][]byte // other messages to send on the general port
}

func (inst *Instance) NetworkUp(now time.Time) Output
func (inst *Instance) NetworkDown()
func (inst *Instance) Tick(now time.Time) Output
func (inst *Instance) SyncTimestamp(seq uint16, ts ptime.Time) Output
func (inst *Instance) SyncFailed(seq uint16)
func (inst *Instance) SyncNotSent(seq uint16)
func (inst *Instance) AnnounceNotSent()
func (inst *Instance) EventMessage(b []byte, rxTS ptime.Time) Output
func (inst *Instance) SetTimingMetadata(md TimingMetadata) (changed bool)
func (inst *Instance) SourceLost()
func (inst *Instance) Next() time.Time
```

- `NetworkUp` makes an Announce due at once and the first Sync due one
  Sync interval later. With `InitialListen`, the first `NetworkUp` instead
  puts the port in LISTENING for `AnnounceReceiptTimeout` announce
  intervals plus a random fraction of one (9.2.6.12), during which it
  sends nothing and ignores Delay_Req; carrier loss before then starts the
  wait afresh. Once the port has been master, carrier loss is not treated
  as a fault (9.2.6.7), so it is master again at once when carrier
  returns. `NetworkDown` abandons any Sync awaiting its timestamp and stops
  scheduling. The sequenceIds continue across a carrier loss.
- `Next` returns when `Tick` is next needed, or the zero time while the
  network is down. The caller sets a timer to it after every event. Each
  message is due one interval after the previous one was due; if `Tick`
  comes more than an interval late, the next one is due one interval after
  `now`, so a stalled caller gets no burst, as with `time.Ticker`.
  `Instance` keeps the monotonic reading of the `now` it is given (it
  never calls `UTC` or `Round(0)`), so `Next` is immune to steps of the
  wall clock.
- `Instance` has no TX timestamp timeout. `SyncFailed` abandons a Sync
  that was sent but whose timestamp did not arrive in time; `SyncNotSent`
  abandons one that was not sent and gives its sequenceId back.
- A Sync that falls due while the previous one is still awaiting its
  timestamp is skipped.
- `SyncTimestamp` returns the Follow_Up when `seq` is the Sync awaiting its
  timestamp. A timestamp for any other Sync is stale and returns nothing.
- `EventMessage` returns a Delay_Resp for a Delay_Req in the configured
  domain, as described under Messages sent, and nothing for anything else.
- `SetTimingMetadata` stores the metadata from satpulsed and reports
  whether it changed, so the caller can log it. `SourceLost` is called
  when the channel's connection closes, with the effect described under
  Timing metadata channel.
- The event and general messages are fixed-size structs, so marshalling them
  fails only on a programmer error; `Instance` panics rather than returning
  such errors.

## TX timestamps: `time/internal/txts`

On Linux, a TX timestamp is not the result of a send. `sendto` returns
once the packet is queued; the timestamp arrives later and independently
on the socket's error queue, identified by the key that `OPT_ID` gave the
packet. `time/internal/txts` turns that into a sender whose timestamps
are reported as events tagged with the caller's own identifiers. It is not
PTP-specific. It uses goroutines, so it is in the application layer, built
on the `time/lib/sockts` primitives.

### Keys

How a sender knows which key a datagram got depends on the kernel:

- **Explicit keys (Linux 6.13 and later).** The `SCM_TS_OPT_ID` control
  message (commit 4aecca4c7680, first in v6.13) sets the key of each UDP
  datagram, overriding the socket's counter. `txts` gives every datagram
  its own key, so matching a timestamp is an exact lookup, and a late
  timestamp for a datagram no longer awaited cannot be mistaken for
  another. chrony uses explicit IDs in the same way.
- **The socket's counter (Linux 6.12 and earlier).** Without
  `SCM_TS_OPT_ID`, the kernel numbers the datagrams sent on the socket
  from 0, and the sender predicts each key. Since v6.8 (commit
  488b6d91b071), a send that fails while the datagram is being built
  gives its key back, but a failure after that, or a timestamp that never
  arrives, can leave predictions and late timestamps out of step. So on
  these kernels `txts` accepts a timestamp only for the exact key it
  predicted, and after any failed send or timeout it reopens the transmit
  socket: the new socket's counter starts at 0, and late timestamps go to
  the old socket's error queue and are discarded with it. This is what
  ptp4l relies on: it allows one outstanding TX timestamp, and a missing
  one faults the port, which closes and reopens its sockets.

Debian 13's kernel (6.12) and Raspberry Pi OS bookworm's (6.12) do not
have `SCM_TS_OPT_ID`; Raspberry Pi's rpi-6.18.y and Fedora's 7.x do. Both
ways are needed.

`sockts.TxConn.Send` sends with `SCM_TS_OPT_ID`. A kernel without it
rejects the unknown control message with `EINVAL` (as v6.12's
`__sock_cmsg_send` does), so on `EINVAL`, `Send` sends the datagram again
without it; if that succeeds, the connection uses the socket's counter
from then on. No datagram is lost by the detection.

### Sender

Roughly:

```go
// Conn is the part of sockts.TxConn that a Sender uses; tests fake it.
type Conn interface {
	// Send sends b with key, and returns the key its timestamp will carry:
	// key itself, or the socket counter's next value when the kernel does
	// not support explicit keys.
	Send(b []byte, key uint32) (uint32, error)
	ExplicitKeys() bool
	TimestampAvailable(timeout time.Duration) bool
	ReadTimestamp() (ts ptime.Time, key uint32, ok bool, err error)
	Close() error
}

// Event reports the TX timestamp of the datagram sent as ID, or Err if it
// could not be sent, has no hardware timestamp, or its timestamp did not
// arrive within the timeout. NotSent is set if it could not be sent.
type Event struct {
	ID      uint16
	TS      ptime.Time
	Err     error
	NotSent bool
}

func NewSender(conn Conn, reopen func() (Conn, error), timeout time.Duration, lg *slog.Logger) *Sender
func (s *Sender) Run(ctx context.Context, events chan<- Event)
func (s *Sender) Send(id uint16, b []byte) bool
```

A `Sender` has two goroutines:

- **owner**: takes each datagram to send, calls `Send` with the next key
  of its own counter, and records the key the datagram will carry against
  its identifier, before it handles anything else, with a deadline
  `timeout` after the send. It matches each timestamp from the reader to
  an identifier by exact key and reports an `Event`; a timestamp whose key
  it does not know is dropped. When a deadline passes first, it reports
  the datagram as timed out and forgets its key. A failed `sendto` is
  reported at once as an `Event` with `Err` and `NotSent`. Without
  explicit keys, a failed send or a timeout also makes the owner reopen
  the connection: it stops the reader, closes the old `Conn`, reports any
  datagrams still pending as failed, opens a new `Conn` with `reopen`, and
  starts a new reader. If `reopen` fails, sends fail until a later send
  succeeds in reopening.
- **reader**: loops on `TimestampAvailable` with a short timeout, checking
  its context between calls, and passes each (key, timestamp) from
  `ReadTimestamp` to the owner.

Because the owner records the key in the same step as the `sendto`, a
timestamp that the reader passes on for that key is always matched after
the key is known. `Send` hands the datagram to the owner without blocking
(a buffer of 1 suffices, since at most one Sync is outstanding); a full
buffer is reported as a failed send. `Send` and the timestamp primitives
use the same fd from different goroutines, which the kernel allows. A
`Conn` is closed only after its reader has stopped, so the fd is never
closed while in use; `Run` returns once the owner and the reader have
stopped. Stopping waits at most the reader's poll timeout. Every send
between the goroutines, and to `events`, also selects on the context.

The timeout belongs here, with the transport that waits for the
timestamp, because it describes the hardware: how long the NIC or PHY
may take to deliver a TX timestamp. Users set it as
`ptp.server.txTimestampTimeout`; `time/app/daemon` resolves it with the
other server settings and passes it down to the `Sender`.

## Running an instance: `ptpgm.InstanceWorker`

`InstanceWorker` owns an `Instance` and runs it for the whole life of the
server process. Roughly:

```go
func InstanceWorker(ctx context.Context, inst *ptp.Instance, metadata net.Listener,
	netCh <-chan NetEvent, txTimestampTimeout time.Duration, lg *slog.Logger)
```

Its loop is the only goroutine that uses the `Instance`, and it only
routes: it waits for an event, calls the corresponding `Instance` method,
hands the resulting `Output` to the network session, resets its timer to
`inst.Next()` (stopping it while `Next` is zero), and logs what the
`Output` reports. It does no I/O, no matching and no goroutine lifecycle
of its own. Each I/O component is its own type in its own file in
`ptpgm`, with its own test:

- **metadata receiver** (whole run): accepts the channel's connection,
  decodes each line and delivers the `TimingMetadata` to the loop, and
  tells the loop when the connection closes.
- **network session** (while the network is up): bundles the components
  below for one period of carrier. It is started with the transports in a
  network-up event and stopped as a unit; it signals when its transports
  are closed.
  - **event receiver**: reads the event socket and delivers each message
    with its RX timestamp.
  - **Sync sender**: a `txts.Sender` on the transmit socket, with the
    sequenceId as identifier and txTimestampTimeout as its timeout, and
    a function to reopen the socket, which the network-up event carries
    with the transports; its events go to the loop, which passes them to
    `SyncTimestamp`, `SyncFailed` or `SyncNotSent`.
  - **general writer**: writes Follow_Up, Delay_Resp and Announce from a
    bounded queue (64 entries). Handing it a message never blocks. Once
    a message is queued, it is sent (9.5.1): the loop stops taking event
    messages while the queue is nearly full, keeping 8 entries for
    Follow_Up and Announce, so excess Delay_Reqs are dropped by the kernel
    on receipt rather than their Delay_Resps dropped here. The writer
    wakes the loop as the queue drains. Only a general socket blocked
    long enough to fill the reserve makes the loop drop a message.

The receiver does very little work per packet, so one goroutine is enough
to start with. If it becomes a bottleneck, the next step is N receive
sockets on port 319 with `SO_REUSEPORT`, each with its own goroutine, as
ptp4u does.

The loop stops reading a component's channels when it stops the
component, and on shutdown, so every send or receive between a
component and the loop also selects on the context that ends the
component: the network session's context for the receiver, the Sync
sender and the writer, and the worker's context for the metadata
receiver.

A network-up event makes the loop start a network session and call
`inst.NetworkUp`. A network-down event makes it call `inst.NetworkDown`
and stop the session. Once the session's transports are closed, the worker
signals the sender of the event, which waits for that before opening
sockets again, so that sockets of two sessions never receive at once.
Events from an earlier session are discarded.

The worker does the logging the `Instance` cannot: rate-limited warnings
for receive errors, missed TX timestamps, send errors and drops; an info
message when the timing metadata changes, and when the channel's
connection opens or closes. Transient errors never stop the server.

On shutdown (the context is canceled), the worker stops every component,
closes the listener and returns once they have all stopped.

## Sockets and hardware timestamping

All sockets are ordinary kernel UDP sockets (`SOCK_DGRAM`), as in linuxptp
and Meta's ptp4u; there are no raw or packet sockets.

### `time/lib/sockts`

All use of `golang.org/x/sys/unix` for packet timestamping is in a
Linux-only library package, `time/lib/sockts`. It is a mild abstraction
over Linux socket hardware timestamping, with nothing specific to PTP or
to satpulse: it is the same kernel mechanism chrony uses for NTP hardware
timestamping. The PTP specifics (ports, multicast group, receive filter)
are arguments. Timestamps are returned as `ptime.Time`, as
`phc.ReadExtts` does. `time/app/daemon` and `ptpgm` do not import
x/sys/unix.

Like `time/phc`, it provides blocking primitives with timeouts and leaves
cancellation, matching and policy to its callers: no contexts, no wakeup
mechanism, no goroutines. Roughly:

```go
// EnableHW enables hardware packet timestamping on an interface
// (SIOCSHWTSTAMP), trying each receive filter in turn.
func EnableHW(ifname string, rxFilters ...RxFilter) error

// RxConn receives datagrams with their hardware RX timestamps.
func ListenRx(ifname string, group netip.Addr, port int) (*RxConn, error)
func (c *RxConn) Read(b []byte) (n int, ts ptime.Time, from netip.AddrPort, err error)

// TxConn sends datagrams and reads their hardware TX timestamps.
func DialTx(ifname string, dst netip.AddrPort) (*TxConn, error)
func (c *TxConn) Send(b []byte, key uint32) (uint32, error)
func (c *TxConn) ExplicitKeys() bool
func (c *TxConn) TimestampAvailable(timeout time.Duration) bool
func (c *TxConn) ReadTimestamp() (ts ptime.Time, key uint32, ok bool, err error)

// DialMulticast returns a plain UDP socket for multicast sends on ifname.
func DialMulticast(ifname string, localPort int, dst netip.AddrPort) (*net.UDPConn, error)
```

`satpulsetool ptp` also needs to read an interface's current timestamping
configuration (`SIOCGHWTSTAMP`) and its capabilities
(`ETHTOOL_GET_TS_INFO`).

`TimestampAvailable` polls the error queue, like `phc.ExttsAvailable`.
`ReadTimestamp` reads one error queue entry without blocking, like
`phc.ReadExtts`, and returns `ok` false when the queue is empty. `Send`
may be called concurrently with the other two; `Close` only after all
have returned.

Server mode calls `EnableHW` with HWTSTAMP_FILTER_PTP_V2_EVENT then
HWTSTAMP_FILTER_PTP_V2_L4_EVENT, and HWTSTAMP_FILTER_ALL is accepted as the
result: the same sequence as linuxptp 3.1.1 `hwts_init` for UDP. tx_type is
HWTSTAMP_TX_ON. It needs CAP_NET_ADMIN.

Sockets bound to ports 319 and 320 set `SO_REUSEADDR`, as ptp4l's do, so
that several programs can share them: ptp4l and `satpulsetool ptp`, or
two servers in different domains. Running two grandmasters in the same
domain is then the user's mistake, as it is with ptp4l. Linux should
deliver a multicast datagram to every socket sharing the port, but a
unicast one to only one of them; to be checked with `satpulsetool ptp`
alongside ptp4l.

Three sockets:

1. **Event receive socket**, bound to port 319 with `SO_REUSEADDR` and
   `SO_BINDTODEVICE`, `IP_MULTICAST_ALL` off, joined to 224.0.1.129 on the
   interface, with `SO_TIMESTAMPING_NEW` (RX hardware, raw hardware). It is
   a `net.UDPConn` created through `net.ListenConfig.Control`; `ReadMsgUDP`
   returns the `SO_TIMESTAMPING_NEW` control message with the RX timestamp.
   Packets with a zero raw hardware timestamp (`ts[2]`) are ignored/dropped.
   Nothing is ever sent on it, so it has no error queue traffic.
2. **Sync transmit socket**, with `SO_TIMESTAMPING_NEW` (TX hardware, raw
   hardware, `OPT_TSONLY`, `OPT_ID`) and `IP_MULTICAST_IF`,
   `IP_MULTICAST_LOOP` off. This one is a plain file descriptor from
   `unix.Socket`. `Send` calls `sendmsg` with `MSG_DONTWAIT` and an
   `SCM_TS_OPT_ID` control message giving the key, falling back to the
   socket's counter as described under Keys, and returns the key the
   timestamp will carry. `TimestampAvailable` calls `unix.Ppoll` for
   `POLLERR` with the given timeout. `ReadTimestamp` calls `recvmsg` with
   `MSG_ERRQUEUE|MSG_DONTWAIT`, skips entries whose
   `ee.Origin != unix.SO_EE_ORIGIN_TIMESTAMPING`, and returns the key from
   `ee.Data`, with an error when the raw hardware timestamp (`ts[2]`) is
   zero. This is the mechanism ptp4u uses. It is not a `net.UDPConn`
   because Go's netpoller treats a wakeup that is only `EPOLLERR` as an
   error (`netpollcheckerr` returns `pollErrNotPollable`), so waiting for
   the error queue through the netpoller does not work. Sync therefore
   leaves from an ephemeral source port rather than 319, which ptp4l
   clients accept.
3. **General socket**, destination port 320, `net.UDPConn`,
   `IP_MULTICAST_IF`, `IP_MULTICAST_LOOP` off, bound to local port 320 as
   ptp4l's is, with `SO_BINDTODEVICE` and `SO_REUSEADDR`. Used only by the
   general writer.

`SO_TIMESTAMPING_NEW` gives a 64-bit-seconds `__kernel_timespec`, which
matters for the 32-bit arm build. Note that `golang.org/x/sys/unix` defines
`unix.SO_TIMESTAMPING_NEW` (no `SCM_TIMESTAMPING_NEW` alias) and its
`unix.ScmTimestamping` uses 32-bit `unix.Timespec` on `arm`, so `sockts`
must decode the 48-byte `[3]struct{ Sec, Nsec int64 }` payload directly.

`SO_BINDTODEVICE` needs `CAP_NET_RAW` before Linux 5.7, which the unit
does not grant, so the server needs Linux 5.7 or later.

## Carrier

Server mode serves the network only while the interface has carrier,
watched with `time/lib/ifwait` as satpulsed does. It waits for the
interface to be up and then for carrier at startup. It starts watching for
loss of carrier as soon as carrier is seen, before it sets anything up, so
a flap during setup is not missed. When carrier returns, it runs
`EnableHW` and opens the sockets again, since the PHY may not keep its
timestamping state without carrier, and sends a network-up event to the
worker; when carrier is lost, it sends a network-down event and waits for
the worker to close the sockets. An error setting up the first time is
fatal; after that it is logged and retried.

The channel and the `Instance` live for the whole run: the CM4/CM5 PHC
does not keep good time without carrier, and satpulsed reports that by
sending not-synchronized metadata (clockClass 52) when it sees carrier
loss, and synchronized metadata only once it has relocked, so clients see
a degraded clock after the link returns until then. Tested on a CM5 by
changing the advertised link modes, which drops carrier with the
interface still up.

## Configuration

Server mode loads `satpulse.toml` exactly as satpulsed's normal mode does:
the same `-f/--config-file` list and `SATPULSE_CONFIG_FILE`, the same
strict decoding of the whole file, and the same validation.

Keys follow IEEE 1588-2019's split between clock-level (`defaultDS`, in
`[ptp]`) and port/server-level (`portDS`, `timestampCorrectionPortDS`, and
server settings, in `[ptp.server]`):

| Table | Key | Default | Notes |
|-------|-----|---------|-------|
| `[phc]` | `interface` | (required in server mode) | same NIC whose PHC satpulsed disciplines |
| `[ptp]` | `domainNumber` | 0 | existing (`defaultDS`) |
| `[ptp]` | `majorSdoId` | 0 | existing (`defaultDS`, transportSpecific) |
| `[ptp]` | `minorSdoId` | 0 | existing (`defaultDS`) |
| `[ptp]` | `priority1` | 128 | `defaultDS` |
| `[ptp]` | `priority2` | 128 | `defaultDS` |
| `[ptp]` | `clockIdentity` | from MAC | `defaultDS`; linuxptp's text format (`001122.fffe.334455`); derived from the MAC as `clockIdentityVersion` says; all zeros also means from MAC |
| `[ptp.server]` | `socketPath` | (required in server mode) | socket of the timing metadata channel |
| `[ptp.server]` | `ptpMinorVersion` | hardware-dependent | `portDS`; see below |
| `[ptp.server]` | `clockIdentityVersion` | `ptpMinorVersion` | 0: EUI-48 MAC a:b:c:d:e:f gives a:b:c:FF:FE:d:e:f (1588-2008, as linuxptp); 1: the MAC followed by 0x53 0x50, "SP" (1588-2019 7.5.2.2.2.2) |
| `[ptp.server]` | `logSyncInterval` | 0 | `portDS` |
| `[ptp.server]` | `logAnnounceInterval` | 1 | `portDS` |
| `[ptp.server]` | `logMinDelayReqInterval` | 0 | `portDS` |
| `[ptp.server]` | `txTimestampTimeout` | hardware-dependent | seconds (`float64`); see below |
| `[ptp.server]` | `ingressLatency` | 0 | nanoseconds (`int64`, `timestampCorrectionPortDS`) |
| `[ptp.server]` | `egressLatency` | 0 | nanoseconds (`int64`, `timestampCorrectionPortDS`) |
| `[ptp.server]` | `initialListen` | false | wait in LISTENING before first becoming master (1588-2019 9.2.6.12); not again when carrier returns |
| `[ptp.server]` | `announceReceiptTimeout` | 3 | `portDS`; 2 to 255 |
| `[log]` | `verbose` | false | existing |

The other numeric defaults are the same in ptp4l 3.1.1 and 4.4, and match
the Delay Request-Response Default PTP Profile. There is no utcOffset
option. All TOML time units follow SatPulse conventions: seconds
(`float64`) for timeouts, nanoseconds (`int64`) for hardware latencies.

- The `[ptp]` table's types (`PTPConfig`, `PTP4LConfig`, `ServerConfig`)
  stay in `time/app/daemon/config.go`.
- `Config.Validate` checks the values of every table in both modes,
  including the `[ptp.server]` ranges. Settings that must be present are
  required only in the mode that needs them: server mode requires
  `phc.interface` and `ptp.server.socketPath`; normal mode requires
  nothing new. An explicit `txTimestampTimeout` that is not shorter than
  the Sync interval is rejected here, in both modes.
- Server mode also rejects reserved values: sdoId and domainNumber
  combinations that Table 2 of 1588-2019 does not permit for UDP, an sdoId
  other than 0 with `ptpMinorVersion` 0, and the all-ones clockIdentity.
  The `[ptp]` keys are shared with ptp4l mode, which is not affected.
- In normal mode, satpulsed sends timing metadata over the channel to a
  non-empty `ptp.server.socketPath`, and PTP management to
  `ptp.ptp4l.udsAddress`; server mode listens on the former. Nothing in
  `satpulse.toml` says whether the server runs: that is controlled by
  whether `satpulse-ptp.service` is enabled. Setting both
  `ptp.ptp4l.udsAddress` and `ptp.server.socketPath` is rejected during
  validation, as is setting server-only `[ptp]` keys (`priority1`,
  `priority2`, `clockIdentity`) when `ptp.ptp4l` is used.
- A portable function in `time/app/daemon` turns the configuration, the
  interface's driver flags and its MAC address into a `ptp.Config`, the
  txTimestampTimeout for `txts`, and the reasons for the chosen defaults,
  which go in the startup log. It repeats the check that
  txTimestampTimeout is shorter than the Sync interval, for a defaulted
  value.
- Every configuration error in server mode, including the mode's
  requirements and the checks after resolving defaults, is a
  `configError`, so satpulsed exits with 78 (EX_CONFIG) and
  `RestartPreventExitStatus` stops systemd restarting it.

### Hardware-dependent defaults

satpulse already identifies the CM4/CM5 from the interface:
`phc.IfDriverFlags` looks at the ethtool driver name and, for `bcmgenet`
(CM4) and `macb` (CM5), at the PHY ID in
`/sys/class/net/<if>/phydev/phy_id`, returning `cm4Flags` for the
BCM54210 PHY. Two new `DriverFlags` bits record what the PTP server needs
to know, set in `cm4Flags` (inserted before `DriverEdges` in
`time/phc/types.go` so the `iota` bitmask stays contiguous):

- `DriverPTPv21Broken`: packet timestamping is broken for PTPv2.1
- `DriverSlowTxTS`: TX timestamps are slow (read over MDIO)

With them, when the option is not set in the config:

- `ptpMinorVersion` is 0 if `DriverPTPv21Broken` is set, otherwise 1.
- `txTimestampTimeout` is 0.1 s (100 ms) if the slow-TX-timestamp flag is
  set (the value the PHC setup page gives for the CM4/CM5), otherwise 0.01 s
  (10 ms, ptp4l 4.x's default; 3.1.1's is 1 ms).

Only hardware known not to handle PTPv2.1 gets 0; anything else is assumed
to handle it. The startup log reports the chosen values and why.

A consequence is that with an Intel NIC the default is 1, so a server with
Windows clients must set `ptpMinorVersion = 0` explicitly.

A Sync's Follow_Up goes out as soon as its TX timestamp arrives, so a
long timeout costs nothing unless a timestamp is dropped. It must be
positive and shorter than the Sync interval; a timeout that is not is a
config error.

## Server mode in satpulsed

- `-p/--ptp-server` selects server mode. `-d/--serial-device` with `-p` is
  a usage error. The other flags apply as in normal mode: `-f`, `-v`, `-s`,
  `-w`, `-V`, `-h`. As in normal mode, `--wait` sets `cfg.PHC.Wait`, and
  server mode waits for the interface to exist and be up when
  `cfg.PHC.Wait` is set, so `--wait` and `[phc] wait` behave the same;
  carrier is waited for either way (see Carrier).
- `daemon.Cmd` loads and validates the configuration and sets up logging
  for both modes, then runs either the normal mode or server mode, with the
  same exit codes. Its startup message includes the mode, so the two
  satpulsed services are easy to tell apart in the journal.
- The carrier watcher selects on the process context when it hands
  sockets to the worker, closing them itself if the context ends first,
  and when it waits for the worker to signal that it has closed them.
- Server mode's wiring is in `time/app/daemon/ptpgm.go`
  (`//go:build linux`): carrier watching, `EnableHW`, opening the `sockts`
  sockets and the channel's listener, and running `ptpgm.InstanceWorker`.
  `time/app/daemon/ptpgm_stub.go` (`//go:build !linux`) makes `-p` fail as
  not supported on the platform.

## `satpulsetool ptp`

A tool, in `time/app/ptpcmd`, for checking that packet hardware
timestamping works on a NIC, as `sdp` is for PHC pins. Its first purpose
is to exercise `sockts` and `txts` on real NICs before the server exists;
it can be extended later. It handles PTP over UDP/IPv4: it sees multicast
PTP messages, and unicast messages addressed to this host, but not
unicast between other hosts, PTP over Ethernet or PTP over IPv6.

```
satpulsetool ptp [-h|--help] [-l|--listen] [--hwtstamp] [-s|--sync]
    [--ptp-minor-version 0|1] [-t|--timeout seconds] [-j|--jsonl]
    interface
```

The interface is a required positional argument. There are three modes,
selected by `-l` and `-s`, which exclude each other. Its tests are of two
kinds. Those that change nothing on the interface can run alongside the
server or ptp4l: describing the interface, and listening. Those that set
up the interface's hardware timestamping need the interface to
themselves: sending, and listening with `--hwtstamp`. These enable it as
the server does (`EnableHW` with HWTSTAMP_FILTER_PTP_V2_EVENT then
HWTSTAMP_FILTER_PTP_V2_L4_EVENT, and HWTSTAMP_TX_ON) and leave it
enabled, since the server and ptp4l set their own configuration when they
start.

- **Describe** (no mode option): shows the interface's PHC, its
  timestamping capabilities, the tx_types and receive filters it supports
  (`ETHTOOL_GET_TS_INFO`), its current tx_type and receive filter
  (`SIOCGHWTSTAMP`). It changes nothing and needs no privileges.
- **Listen** (`-l`): shows each PTP message received on ports 319 and 320,
  with the time it was read, its hardware RX timestamp if it has one, its
  source address and port, and the header fields that identify it
  (messageType, version, domainNumber, sdoId, sourcePortIdentity,
  sequenceId). Its sockets set `SO_REUSEADDR`, so it can run alongside
  ptp4l or the server. Without `--hwtstamp` it changes nothing, so
  messages carry RX timestamps only if something else has enabled
  timestamping; with `--hwtstamp` it enables it first. Run on one machine
  while another runs `-s`, it tests RX timestamping with no server or
  ptp4l involved.
- **Sync** (`-s`): enables hardware timestamping and sends test Syncs, one
  every 1/8 s, each after the previous one's TX timestamp has arrived or
  timed out. They are in domain 0 (which some switches require), from a
  made-up clockIdentity (the interface's MAC followed by 0x54 0x53, "TS"),
  with no Announce, so that no PTP instance acts on them. The Syncs
  alternate between PTPv2.0 and PTPv2.1, unless `--ptp-minor-version`
  selects one, so that it finds out by experiment whether the hardware
  timestamps PTPv2.1, rather than relying on the driver flags, which know
  only the hardware already checked. For each Sync it shows the TX
  timestamp and how long it took to arrive, or that it did not arrive
  within 1 s; at the end it shows, for each version, how many arrived,
  the minimum, median and maximum time taken, and whether the kernel took
  explicit TX timestamp keys.

`-t` gives how long listen and sync modes run (default 10 s; 0 means until
interrupted). `-j` writes JSON Lines in every mode. As with `pps`, the exit
status is 2 if listen mode received no message or sync mode got no TX
timestamp.

Showing the driver flags, the suggested `txTimestampTimeout`, and
decoding the message bodies (with `time/lib/pmc` for Management) can come
later.

## Server status reporting

The channel becomes two-way. The server sends a `status` message every few
seconds and at once on a change of state: whether it is serving, carrier,
and counts of messages sent, missed and dropped. There is no handshake:
each status carries a version number, so that its content can evolve, and
satpulsed ignores a status whose version it does not know. The server
writes status with a deadline, and closes the connection if satpulsed
stops reading.

In satpulsed, the observers are used only by `gpsevent.Dispatcher.Run`,
which also reopens their log files on SIGHUP and releases them on exit. So
the reader of the connection passes each `status` to `Run` over a Go
channel, and `Run` calls a new `obs.Observer` method, `PTPServerStatus`,
so the existing observers can use it: `promobs` as metrics, and a log
observer for a JSONL file in `/var/log/satpulse`. The status's JSON is the
struct the observers receive.

Later, the dashboard shows the status through `sseobs`, and the server
reports the clients it sees, which needs the receiver to keep each
packet's source address.

## Packaging and docs

- systemd unit `configs/satpulse-ptp.service`, with
  `ExecStart=/usr/sbin/satpulsed --ptp-server --wait --systemd-log -f /etc/satpulse.toml`,
  ordered `After=network-online.target` / `Wants=network-online.target`
  (matching `configs/ptp4l.service`; satpulsed retries the channel), with
  `CAP_NET_ADMIN`, `CAP_NET_BIND_SERVICE`, `RuntimeDirectory=` for the
  channel's socket, `RestartPreventExitStatus=64 77 78`, hardening options
  matching `configs/satpulse@.service`, and
  `Documentation=man:satpulsed(8)`. `Makefile` `install`/`uninstall` and
  deb/rpm packaging install it.
  Open: whether the unit runs the server as an unprivileged user
  (`DynamicUser=` or a dedicated user, with `AmbientCapabilities=`), for
  isolation beyond the capability set. It does not change the code, but
  that user must be able to read `satpulse.toml`, which may hold
  credentials, and satpulsed must be able to connect to the socket.
- Update `configs/satpulse.toml`, `configs/config-schema.json`, and
  `docs/man/satpulse.toml.5.md` for the new `[ptp]` and `[ptp.server]`
  keys; document `--ptp-server` and server mode in
  `docs/man/satpulsed.8.md`; `docs/setup/ptpd.md` for the server
  (conformance, kernel version, firewall); a page documenting the timing
  metadata channel; a man page for `satpulsetool ptp`; entries in
  `docs/internals/packages.md` for `time/lib/ptp`, `time/lib/sockts`,
  `time/internal/txts` and `time/app/ptpcmd`, and updated entries for
  `time/lib/ptpmsg` and `time/internal/ptpgm`; and a NEWS entry for each
  user-visible phase.

## Testing

- `time/lib/ptpmsg`: marshal/unmarshal round trips against byte strings
  for each message type and both minor versions; both clockIdentity
  constructions.
- `time/lib/sockts`: decoding of the timestamping control messages and
  `sock_extended_err` against byte strings.
- `time/internal/txts`: a `Sender` with a fake `Conn` in a
  `testing/synctest` bubble: matching keys to identifiers, a timestamp
  that reaches the owner just after its send, the timeout and a timestamp
  arriving after it, a failed `sendto` reported as not sent, reopening
  without explicit keys, and stopping with the `Conn` closed only after
  both goroutines have stopped.
- `satpulsetool ptp`: run on each NIC and kernel the server targets, alone
  and alongside ptp4l.
- The timing metadata sender: with a fake listener, the metadata sent on
  connecting and on each change, and reconnection; and by hand with
  `socat UNIX-LISTEN:<path> -`.
- `time/lib/ptp`: `Instance` is driven with events and its output checked,
  deterministically and without fakes or `testing/synctest`: Delay_Resp
  from Delay_Req (copied fields, latency adjustment, domain filtering, own
  port identity and unicast ignored); Announce from the timing metadata
  and the fixed values; Sync and Follow_Up pairing and sequenceIds,
  including sequenceIds given back; stale timestamps and failed Syncs; a
  Sync falling due while one is outstanding; scheduling, including a late
  `Tick`; network up and down; LISTENING at the first `NetworkUp` only;
  the effect of `SourceLost`.
- `time/internal/ptpgm`: each component on its own (the metadata receiver;
  the general writer; a network session closing its transports when
  stopped), and `InstanceWorker`'s routing in a `testing/synctest` bubble
  with fake components: timed sends, the general queue under load,
  carrier loss and return with the sockets closed before the signal, the
  channel closing, and shutdown.
- `time/app/daemon`: validation in both modes, the mode-specific
  requirements and reserved values, resolution of the hardware-dependent
  defaults, and `-d` with `-p` rejected.
- Hardware: an Intel NIC (i210 or i226), a CM4/CM5 and an stmmac NIC as
  server, with ptp4l 3.1.1, ptp4l 4.x and Windows as clients, satpulsed
  sending the timing metadata; carrier loss; `initialListen`.

## Phasing

All phases build on the prerequisite, PR 577. Phases 1, 2a and 3 take
their code from the `ptpd` branch as PRs of their own. Phase 4 is `ptpd`
itself (PR 576): once phases 1 to 3 are merged, master is merged into
`ptpd`, whose new commits then replace PTP management with the channel's
receiving end, so that its diff against master is phase 4 alone.

1. **PTP messages** (depends on 577): the additions to `time/lib/ptpmsg`.
2. **PTP tool**, in two PRs:
   1. **Timestamped sockets** (2a, depends on 577): `time/lib/sockts`
      and `time/internal/txts`.
   2. **`satpulsetool ptp`** (2b, depends on 1 and 2a): the tool, with the
      additions to `time/lib/sockts` that it needs. It can ship on its
      own.
3. **Timing metadata channel** (depends on 577): `ptp.TimingMetadata`,
   satpulsed's sending end, and the page documenting the channel.
4. **PTP server** (depends on 1, 2 and 3): `ptp.Instance`, the
   `InstanceWorker` and its components including the receiving end of the
   channel, server mode and its configuration, the unit, packaging and
   docs.
5. **Server status reporting** (depends on 4): `status` from the server,
   and the observer method, with metrics and the JSONL log.
6. **Dashboard** (depends on 5): the server's status in satpulsed's web UI.
7. **Clients** (depends on 5): the clients the server sees, in the status
   and the dashboard.
