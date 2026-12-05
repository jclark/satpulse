package ptp

import (
	"encoding"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
	"github.com/jclark/satpulse/time/lib/ptpmsg"
)

// Config holds the settings an Instance runs with, after hardware-dependent
// defaults have been applied.
type Config struct {
	ClockIdentity          ptpmsg.ClockIdentity
	DomainNumber           uint8
	MajorSdoID             uint8
	MinorSdoID             uint8
	Priority1              uint8
	Priority2              uint8
	PTPMinorVersion        uint8 // 0 for PTPv2.0, as linuxptp 3.1.1 sends; 1 for PTPv2.1
	LogSyncInterval        int8  // from MinLogInterval to MaxLogInterval, as are the others
	LogAnnounceInterval    int8
	LogMinDelayReqInterval int8
	IngressLatency         time.Duration // subtracted from RX timestamps
	EgressLatency          time.Duration // added to TX timestamps
	// InitialListen makes the port wait in the LISTENING state before it
	// first becomes master, for AnnounceReceiptTimeout announce intervals
	// plus a random fraction of one, as IEEE 1588-2019 9.2.6.12 specifies.
	InitialListen          bool
	AnnounceReceiptTimeout uint8
}

// Instance is a PTP Instance for the case that satpulse implements. It acts
// only as grandmaster, with no BMCA, and has a single port, which uses the
// two-step end-to-end delay mechanism. With Config.InitialListen, the port
// waits in LISTENING once, when the network first comes up; otherwise, and
// whenever the network comes up again, it is master at once, since loss of
// carrier is not a fault that takes it out of MASTER. The UTC offset it advertises is fixed
// at 37 s, and it never advertises a leap second.
//
// Instance holds the protocol state and does no I/O, starts no goroutines
// and never reads the clock. The caller drives it with events, gives it the
// current time, and sends the messages it returns: Sync on the event port
// and the others on the general port, by UDP/IPv4 multicast. It is not safe
// for concurrent use.
type Instance struct {
	cfg              Config
	syncInterval     time.Duration
	announceInterval time.Duration
	md               TimingMetadata
	up               bool
	syncSeq          uint16
	announceSeq      uint16
	syncPending      bool // a Sync is awaiting its TX timestamp
	pendingSeq       uint16
	nextSync         time.Time
	nextAnnounce     time.Time
	listened         bool      // the port has been master
	listenUntil      time.Time // while listening, when the port becomes master
	random           func() float64
}

const (
	fixedUTCOffset = 37
	portNumber     = 1
)

// MinLogInterval and MaxLogInterval bound the log message intervals in a
// Config.
const (
	MinLogInterval = -7
	MaxLogInterval = 7
)

// NewInstance returns an Instance with the given configuration. Until
// SetTimingMetadata is called, it advertises InitialTimingMetadata.
func NewInstance(cfg Config) *Instance {
	for _, v := range []int8{cfg.LogSyncInterval, cfg.LogAnnounceInterval, cfg.LogMinDelayReqInterval} {
		if v < MinLogInterval || v > MaxLogInterval {
			panic(fmt.Sprintf("ptp.NewInstance: log interval %d out of range", v))
		}
	}
	return &Instance{
		cfg:              cfg,
		syncInterval:     LogIntervalDuration(cfg.LogSyncInterval),
		announceInterval: LogIntervalDuration(cfg.LogAnnounceInterval),
		md:               InitialTimingMetadata(),
		listened:         !cfg.InitialListen,
		random:           rand.Float64,
	}
}

// InitialTimingMetadata returns the timing metadata an Instance advertises
// before its first SetTimingMetadata: that of a clock with no traceability,
// with the default clockClass, 248, and an internal oscillator as its time
// source.
func InitialTimingMetadata() TimingMetadata {
	return TimingMetadata{
		ClockQuality: ptpmsg.ClockQuality{
			ClockClass:              ptpmsg.ClockClassDefault,
			ClockAccuracy:           ptpmsg.ClockAccuracyUnknown,
			OffsetScaledLogVariance: ptpmsg.OffsetScaledLogVarianceUnknown,
		},
		TimeSource: ptpmsg.TimeSourceInternalOscillator,
	}
}

// LogIntervalDuration returns the duration of a logMessageInterval value:
// 2 to the power of logInterval seconds.
func LogIntervalDuration(logInterval int8) time.Duration {
	if logInterval >= 0 {
		return time.Second << uint(logInterval)
	}
	return time.Second >> uint(-logInterval)
}

// Output holds the messages the caller must send after an event.
type Output struct {
	// Sync, if non-nil, is a Sync message to send on the event port. The
	// caller must report its TX timestamp with SyncTimestamp, the failure
	// to get one with SyncFailed, or that it was not sent with SyncNotSent.
	Sync    []byte
	SyncSeq uint16 // the sequenceId of Sync
	// FollowUp, if non-nil, is a Follow_Up to send on the general port. It
	// must be sent before the next Sync.
	FollowUp []byte
	// Announce, if non-nil, is an Announce to send on the general port. If
	// the caller drops it without trying to send it, it must say so with
	// AnnounceNotSent; an attempt that fails leaves a gap in the sequenceIds.
	Announce    []byte
	AnnounceSeq uint16   // the sequenceId of Announce
	General     [][]byte // other messages to send on the general port
}

// NetworkUp tells inst that it can send on the network, from now. An
// Announce is due at once and the first Sync one Sync interval later, unless
// the port has still to wait in LISTENING; it then starts waiting afresh,
// since it could not listen while the network was down. It must not be
// called while the network is up.
func (inst *Instance) NetworkUp(now time.Time) Output {
	if inst.up {
		panic("ptp.Instance.NetworkUp: the network is already up")
	}
	inst.up = true
	inst.syncPending = false
	if !inst.listened {
		timeout := float64(inst.cfg.AnnounceReceiptTimeout) + inst.random()
		inst.listenUntil = now.Add(time.Duration(timeout * float64(inst.announceInterval)))
		return Output{}
	}
	inst.becomeMaster(now)
	return inst.Tick(now)
}

// becomeMaster makes an Announce due at now and the first Sync one Sync
// interval later.
func (inst *Instance) becomeMaster(now time.Time) {
	inst.listened = true
	inst.nextAnnounce = now
	inst.nextSync = now.Add(inst.syncInterval)
}

// NetworkDown tells inst that it can no longer send on the network. It
// abandons any Sync awaiting its TX timestamp. The sequenceIds continue
// when the network comes up again.
func (inst *Instance) NetworkDown() {
	inst.up = false
	inst.syncPending = false
	inst.nextSync = time.Time{}
	inst.nextAnnounce = time.Time{}
}

// Next returns the time at which inst next needs Tick, or the zero time if
// the network is down. It keeps the monotonic clock reading of the times
// given to NetworkUp and Tick.
func (inst *Instance) Next() time.Time {
	if !inst.up {
		return time.Time{}
	}
	if !inst.listened {
		return inst.listenUntil
	}
	if inst.nextSync.Before(inst.nextAnnounce) {
		return inst.nextSync
	}
	return inst.nextAnnounce
}

// Tick returns the messages that are due at now. A Sync that falls due
// while the previous one is still awaiting its TX timestamp is skipped.
func (inst *Instance) Tick(now time.Time) Output {
	var out Output
	if !inst.up {
		return out
	}
	if !inst.listened {
		if now.Before(inst.listenUntil) {
			return out
		}
		inst.becomeMaster(inst.listenUntil)
	}
	if !now.Before(inst.nextSync) {
		inst.nextSync = nextDue(inst.nextSync, now, inst.syncInterval)
		if !inst.syncPending {
			out.SyncSeq = inst.syncSeq
			out.Sync = inst.buildSync(inst.syncSeq)
			inst.syncPending = true
			inst.pendingSeq = inst.syncSeq
			inst.syncSeq++
		}
	}
	if !now.Before(inst.nextAnnounce) {
		inst.nextAnnounce = nextDue(inst.nextAnnounce, now, inst.announceInterval)
		out.AnnounceSeq = inst.announceSeq
		out.Announce = inst.buildAnnounce(inst.announceSeq)
		inst.announceSeq++
	}
	return out
}

// nextDue returns when a message that was due at due is next due, given
// that it is now. A caller that is more than an interval late gets no
// burst of messages, as with time.Ticker.
func nextDue(due, now time.Time, interval time.Duration) time.Time {
	next := due.Add(interval)
	if !next.After(now) {
		next = now.Add(interval)
	}
	return next
}

// SyncTimestamp reports the TX timestamp of the Sync with sequenceId seq.
// It returns the Follow_Up for that Sync, or nothing if the Sync is no
// longer awaiting its timestamp.
func (inst *Instance) SyncTimestamp(seq uint16, ts ptime.Time) Output {
	var out Output
	if !inst.syncPending || seq != inst.pendingSeq {
		return out
	}
	inst.syncPending = false
	out.FollowUp = inst.buildFollowUp(seq, ts)
	return out
}

// SyncFailed reports that the Sync with sequenceId seq was sent but its TX
// timestamp did not arrive in time. It abandons that Sync, so it gets no
// Follow_Up.
func (inst *Instance) SyncFailed(seq uint16) {
	if inst.syncPending && seq == inst.pendingSeq {
		inst.syncPending = false
	}
}

// AnnounceNotSent reports that the Announce with sequenceId seq was not
// sent. If it is the last Announce built, the next Announce takes its
// sequenceId, since each Announce sent must have a sequenceId one greater
// than the previous one.
func (inst *Instance) AnnounceNotSent(seq uint16) {
	if seq == inst.announceSeq-1 {
		inst.announceSeq = seq
	}
}

// SyncNotSent reports that the Sync with sequenceId seq was not sent. It
// abandons that Sync, and the next Sync takes its sequenceId, since each
// Sync sent must have a sequenceId one greater than the previous one. The
// Sync awaiting its timestamp is always the last one built.
func (inst *Instance) SyncNotSent(seq uint16) {
	if inst.syncPending && seq == inst.pendingSeq {
		inst.syncPending = false
		inst.syncSeq = seq
	}
}

// EventMessage handles a message received on the event port, with its RX
// timestamp. It returns the Delay_Resp for a Delay_Req in inst's domain,
// and nothing for any other message, or for any message while the network
// is down or the port is in LISTENING. A Delay_Req from inst's own port
// identity, which can come only from a duplicate clockIdentity or a
// reflecting network, is ignored, as for a message the port itself sent.
// A Delay_Req with the unicastFlag set is ignored, as IEEE 1588-2019
// requires of a port that cannot send a unicast Delay_Resp.
func (inst *Instance) EventMessage(b []byte, rxTS ptime.Time) Output {
	var out Output
	if !inst.up || !inst.listened {
		return out
	}
	req, err := ptpmsg.UnmarshalDelayReq(b)
	if err != nil || !inst.matchDomain(&req.Header) || req.SourcePortIdentity == inst.sourcePort() ||
		req.FlagField&ptpmsg.FlagUnicast != 0 {
		return out
	}
	out.General = append(out.General, inst.buildDelayResp(req, rxTS))
	return out
}

// SetTimingMetadata sets the timing metadata that inst advertises, and
// reports whether it changed.
func (inst *Instance) SetTimingMetadata(md TimingMetadata) (changed bool) {
	changed = md != inst.md
	inst.md = md
	return changed
}

// SourceLost tells inst that its source of timing metadata has gone. Unless
// it is still advertising InitialTimingMetadata, it then advertises
// clockClass 52, with clockAccuracy and offsetScaledLogVariance unknown, an
// internal oscillator as its time source, and no traceability.
func (inst *Instance) SourceLost() {
	if inst.md == InitialTimingMetadata() {
		return
	}
	inst.md = TimingMetadata{
		ClockQuality: ptpmsg.ClockQuality{
			ClockClass:              ptpmsg.ClockClassDegradedA,
			ClockAccuracy:           ptpmsg.ClockAccuracyUnknown,
			OffsetScaledLogVariance: ptpmsg.OffsetScaledLogVarianceUnknown,
		},
		TimeSource: ptpmsg.TimeSourceInternalOscillator,
	}
}

func (inst *Instance) matchDomain(h *ptpmsg.Header) bool {
	return h.DomainNumber == inst.cfg.DomainNumber &&
		h.MajorSdoID() == inst.cfg.MajorSdoID &&
		h.MinorSdoID == inst.cfg.MinorSdoID
}

func (inst *Instance) sourcePort() ptpmsg.PortIdentity {
	return ptpmsg.PortIdentity{
		ClockIdentity: inst.cfg.ClockIdentity,
		PortNumber:    portNumber,
	}
}

func (inst *Instance) initHeader(h *ptpmsg.Header, mt ptpmsg.MessageType, length uint16) {
	h.Init(mt, inst.cfg.PTPMinorVersion, length)
	h.SetMajorSdoID(inst.cfg.MajorSdoID)
	h.DomainNumber = inst.cfg.DomainNumber
	h.MinorSdoID = inst.cfg.MinorSdoID
	h.SourcePortIdentity = inst.sourcePort()
}

func (inst *Instance) buildSync(seq uint16) []byte {
	var m ptpmsg.SyncMsg
	inst.initHeader(&m.Header, ptpmsg.MessageTypeSync, ptpmsg.SyncLength)
	m.FlagField = ptpmsg.FlagTwoStep
	m.SequenceID = seq
	m.SetLogMessageInterval(inst.cfg.LogSyncInterval)
	return mustMarshal(&m)
}

func (inst *Instance) buildFollowUp(seq uint16, txTS ptime.Time) []byte {
	var m ptpmsg.FollowUpMsg
	inst.initHeader(&m.Header, ptpmsg.MessageTypeFollowUp, ptpmsg.FollowUpLength)
	m.SequenceID = seq
	m.SetLogMessageInterval(inst.cfg.LogSyncInterval)
	m.PreciseOriginTimestamp = ptpmsg.TimestampFromTime(txTS.Add(inst.cfg.EgressLatency))
	return mustMarshal(&m)
}

func (inst *Instance) buildDelayResp(req *ptpmsg.DelayReqMsg, rxTS ptime.Time) []byte {
	var m ptpmsg.DelayRespMsg
	inst.initHeader(&m.Header, ptpmsg.MessageTypeDelayResp, ptpmsg.DelayRespLength)
	m.DomainNumber = req.DomainNumber
	m.CorrectionField = req.CorrectionField
	m.SequenceID = req.SequenceID
	m.SetLogMessageInterval(inst.cfg.LogMinDelayReqInterval)
	m.ReceiveTimestamp = ptpmsg.TimestampFromTime(rxTS.Add(-inst.cfg.IngressLatency))
	m.RequestingPortIdentity = req.SourcePortIdentity
	return mustMarshal(&m)
}

func (inst *Instance) buildAnnounce(seq uint16) []byte {
	var m ptpmsg.AnnounceMsg
	md := &inst.md
	inst.initHeader(&m.Header, ptpmsg.MessageTypeAnnounce, ptpmsg.AnnounceLength)
	flags := ptpmsg.CurrentUTCOffsetValid | ptpmsg.PTPTimescale
	if md.TimeTraceable {
		flags |= ptpmsg.TimeTraceable
	}
	if md.FrequencyTraceable {
		flags |= ptpmsg.FrequencyTraceable
	}
	m.SetTimeFlags(flags)
	m.SequenceID = seq
	m.SetLogMessageInterval(inst.cfg.LogAnnounceInterval)
	m.CurrentUTCOffset = fixedUTCOffset
	m.GrandmasterPriority1 = inst.cfg.Priority1
	m.GrandmasterClockQuality = md.ClockQuality
	m.GrandmasterPriority2 = inst.cfg.Priority2
	m.GrandmasterIdentity = inst.cfg.ClockIdentity
	m.StepsRemoved = 0
	m.TimeSource = md.TimeSource
	return mustMarshal(&m)
}

// mustMarshal marshals one of the fixed-size event or general messages,
// which fails only on a programmer error.
func mustMarshal(m encoding.BinaryMarshaler) []byte {
	b, err := m.MarshalBinary()
	if err != nil {
		panic(err)
	}
	return b
}
