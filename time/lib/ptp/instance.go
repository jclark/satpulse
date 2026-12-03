// Package ptp implements the IEEE 1588 Precision Time Protocol, using the
// message types of ptpmsg and the management messages of pmc.
package ptp

import (
	"encoding"
	"math/rand/v2"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
	"github.com/jclark/satpulse/time/lib/pmc"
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
	LogSyncInterval        int8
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
	gs               pmc.GrandmasterSettings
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

// NewInstance returns an Instance with the given configuration. Until a SET
// of GRANDMASTER_SETTINGS_NP, it advertises InitialGrandmasterSettings.
func NewInstance(cfg Config) *Instance {
	return &Instance{
		cfg:              cfg,
		syncInterval:     LogIntervalDuration(cfg.LogSyncInterval),
		announceInterval: LogIntervalDuration(cfg.LogAnnounceInterval),
		gs:               InitialGrandmasterSettings(),
		listened:         !cfg.InitialListen,
		random:           rand.Float64,
	}
}

// InitialGrandmasterSettings returns the settings an Instance advertises
// before its first update: what ptp4l advertises by default as a master,
// except that the UTC offset is 37 s and valid. Its clockClass is the
// default, 248, since the clock has no traceability until it has been
// synchronized.
func InitialGrandmasterSettings() pmc.GrandmasterSettings {
	return pmc.GrandmasterSettings{
		ClockQuality: ptpmsg.ClockQuality{
			ClockClass:              ptpmsg.ClockClassDefault,
			ClockAccuracy:           ptpmsg.ClockAccuracyUnknown,
			OffsetScaledLogVariance: ptpmsg.OffsetScaledLogVarianceUnknown,
		},
		UTCOffset:  fixedUTCOffset,
		TimeFlags:  ptpmsg.CurrentUTCOffsetValid | ptpmsg.PTPTimescale,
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
	// it cannot be sent, the caller must say so with AnnounceNotSent before
	// handing inst any other event.
	Announce []byte
	General  [][]byte // other messages to send on the general port
}

// NetworkUp tells inst that it can send on the network, from now. An
// Announce is due at once and the first Sync one Sync interval later, unless
// the port has still to wait in LISTENING; it then starts waiting afresh,
// since it could not listen while the network was down.
func (inst *Instance) NetworkUp(now time.Time) Output {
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

// AnnounceNotSent reports that the Announce in the last Output was not sent.
// The next Announce takes its sequenceId, since each Announce sent must have
// a sequenceId one greater than the previous one.
func (inst *Instance) AnnounceNotSent() {
	inst.announceSeq--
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
// and nothing for any other message, or for any message while the port is
// in LISTENING. A Delay_Req from inst's own port
// identity, which can come only from a duplicate clockIdentity or a
// reflecting network, is ignored, as for a message the port itself sent.
// A Delay_Req with the unicastFlag set is ignored, as IEEE 1588-2019
// requires of a port that cannot send a unicast Delay_Resp.
func (inst *Instance) EventMessage(b []byte, rxTS ptime.Time) Output {
	var out Output
	if !inst.listened {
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
	gs := &inst.gs
	inst.initHeader(&m.Header, ptpmsg.MessageTypeAnnounce, ptpmsg.AnnounceLength)
	m.SetTimeFlags(gs.TimeFlags)
	m.SequenceID = seq
	m.SetLogMessageInterval(inst.cfg.LogAnnounceInterval)
	m.CurrentUTCOffset = gs.UTCOffset
	m.GrandmasterPriority1 = inst.cfg.Priority1
	m.GrandmasterClockQuality = gs.ClockQuality
	m.GrandmasterPriority2 = inst.cfg.Priority2
	m.GrandmasterIdentity = inst.cfg.ClockIdentity
	m.StepsRemoved = 0
	m.TimeSource = gs.TimeSource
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

// GrandmasterSettings returns the grandmaster settings that inst
// advertises.
func (inst *Instance) GrandmasterSettings() pmc.GrandmasterSettings {
	return inst.gs
}

// Management handles a management message and returns the reply, or nil if
// there is none. It supports GET and SET of GRANDMASTER_SETTINGS_NP, which
// satpulsed uses with ptp4l, and answers any other management ID with
// NO_SUCH_ID; it ignores RESPONSE and ACKNOWLEDGE. Of the time flags, a SET
// sets only ptpTimescale, timeTraceable and frequencyTraceable, and the UTC
// offset is not taken from it: the stored settings always have an offset of
// 37 s, valid, and no leap second, so a GET shows what Announce sends.
// changed reports whether a SET changed the settings. An error means that
// req is malformed. As with ptp4l, a message for another domain, or whose
// target clockIdentity is neither inst's nor the wildcard, is ignored.
func (inst *Instance) Management(req []byte) (reply []byte, changed bool, err error) {
	prefix, mid, err := pmc.UnmarshalMgmtPrefix(req)
	if err != nil {
		return nil, false, err
	}
	if prefix.ActionField == pmc.ActionResponse || prefix.ActionField == pmc.ActionAcknowledge {
		return nil, false, nil
	}
	if prefix.DomainNumber != inst.cfg.DomainNumber {
		return nil, false, nil
	}
	if target := prefix.TargetPortIdentity.ClockIdentity; target != ptpmsg.AnyClockIdentity() && target != inst.cfg.ClockIdentity {
		return nil, false, nil
	}
	if mid != pmc.MIDGrandmasterSettings {
		reply, err = pmc.NewMgmtErrorResponseMsg(prefix, inst.sourcePort(), pmc.MEIDNoSuchID, mid).MarshalBinary()
		return reply, false, err
	}
	switch prefix.ActionField {
	case pmc.ActionGet:
		reply, err = pmc.NewMgmtResponseMsg(prefix, inst.sourcePort(), inst.gs).MarshalBinary()
		return reply, false, err
	case pmc.ActionSet:
		// Decode only the TLV, which UnmarshalMgmtPrefix has checked lies
		// within req.
		msg, err := pmc.UnmarshalMgmtMsg(req[:pmc.SizeofMgmtMsgPrefix+int(prefix.TLVLength)])
		if err != nil {
			return nil, false, err
		}
		gs := sanitizeGrandmasterSettings(msg.(*pmc.GrandmasterSettingsMsg).V.Data)
		changed = gs != inst.gs
		inst.gs = gs
		reply, err = pmc.NewMgmtResponseMsg(prefix, inst.sourcePort(), gs).MarshalBinary()
		return reply, changed, err
	default:
		reply, err = pmc.NewMgmtErrorResponseMsg(prefix, inst.sourcePort(), pmc.MEIDNotSupported, mid).MarshalBinary()
		return reply, false, err
	}
}

// sanitizeGrandmasterSettings fixes the UTC offset at 37 s, valid, and
// clears the leap flags. It also clears synchronizationUncertain, which
// Instance does not implement, and the reserved bit, which must be sent as 0.
func sanitizeGrandmasterSettings(gs pmc.GrandmasterSettings) pmc.GrandmasterSettings {
	gs.UTCOffset = fixedUTCOffset
	gs.TimeFlags &= ptpmsg.PTPTimescale | ptpmsg.TimeTraceable | ptpmsg.FrequencyTraceable
	gs.TimeFlags |= ptpmsg.CurrentUTCOffsetValid
	return gs
}
