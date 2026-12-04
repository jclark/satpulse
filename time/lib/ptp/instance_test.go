package ptp

import (
	"encoding/binary"
	"reflect"
	"testing"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
	"github.com/jclark/satpulse/time/lib/ptpmsg"
)

var (
	testClockID   = ptpmsg.ClockIdentity{0x01, 0x02, 0x03, 0xff, 0xfe, 0x04, 0x05, 0x06}
	testPort      = ptpmsg.PortIdentity{ClockIdentity: testClockID, PortNumber: 1}
	testClientID  = ptpmsg.PortIdentity{ClockIdentity: ptpmsg.ClockIdentity{0xaa, 0xbb, 0xcc, 0xff, 0xfe, 0xdd, 0xee, 0xff}, PortNumber: 3}
	testEpochTime = ptime.Time(1796100000 * 1_000_000_000)
)

func testInstance(minor uint8) *Instance {
	return NewInstance(testConfig(minor))
}

func testConfig(minor uint8) Config {
	return Config{
		ClockIdentity:          testClockID,
		DomainNumber:           2,
		MajorSdoID:             1,
		Priority1:              64,
		Priority2:              128,
		PTPMinorVersion:        minor,
		LogSyncInterval:        0,
		LogAnnounceInterval:    1,
		LogMinDelayReqInterval: -1,
		IngressLatency:         500,
		EgressLatency:          250,
	}
}

func delayReq(domain uint8) []byte {
	return delayReqFrom(domain, testClientID)
}

// unicast returns msg with the unicastFlag set.
func unicast(msg []byte) []byte {
	msg[6] |= byte(ptpmsg.FlagUnicast >> 8)
	return msg
}

func delayReqFrom(domain uint8, from ptpmsg.PortIdentity) []byte {
	var req ptpmsg.DelayReqMsg
	req.Init(ptpmsg.MessageTypeDelayReq, 1, ptpmsg.DelayReqLength)
	req.SetMajorSdoID(1)
	req.DomainNumber = domain
	req.CorrectionField = 0x12340000
	req.SequenceID = 77
	req.SourcePortIdentity = from
	return mustMarshal(&req)
}

func TestEventMessage(t *testing.T) {
	sync := mustMarshal(&ptpmsg.SyncMsg{Header: ptpmsg.Header{MajorSdoIDMessageType: 0x10, Version: 0x12, DomainNumber: 2}})
	tests := []struct {
		name   string
		minor  uint8
		down   bool // the network is down
		msg    []byte
		expect []ptpmsg.DelayRespMsg
	}{
		{"PTPv2.0", 0, false, delayReq(2), []ptpmsg.DelayRespMsg{delayResp(0x02, ptpmsg.ControlDelayResp)}},
		{"PTPv2.1", 1, false, delayReq(2), []ptpmsg.DelayRespMsg{delayResp(0x12, 0)}},
		{"other domain", 1, false, delayReq(3), nil},
		{"own port identity", 1, false, delayReqFrom(2, testPort), nil},
		{"unicast", 1, false, unicast(delayReq(2)), nil},
		{"not Delay_Req", 1, false, sync, nil},
		{"too short", 1, false, delayReq(2)[:40], nil},
		{"network down", 1, true, delayReq(2), nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inst := testInstance(tc.minor)
			if !tc.down {
				inst.NetworkUp(time.Unix(0, 0))
			}
			out := inst.EventMessage(tc.msg, testEpochTime+1000)
			var got []ptpmsg.DelayRespMsg
			for _, b := range out.General {
				var m ptpmsg.DelayRespMsg
				if err := m.UnmarshalBinary(b); err != nil {
					t.Fatal(err)
				}
				got = append(got, m)
			}
			if out.Sync != nil {
				t.Errorf("unexpected Sync")
			}
			if !reflect.DeepEqual(got, tc.expect) {
				t.Errorf("got  %+v\nwant %+v", got, tc.expect)
			}
		})
	}
}

func delayResp(version uint8, ctrl ptpmsg.Control) ptpmsg.DelayRespMsg {
	return ptpmsg.DelayRespMsg{
		Header: ptpmsg.Header{
			MajorSdoIDMessageType: 0x19,
			Version:               version,
			MessageLength:         ptpmsg.DelayRespLength,
			DomainNumber:          2,
			CorrectionField:       0x12340000,
			SourcePortIdentity:    testPort,
			SequenceID:            77,
			ControlField:          ctrl,
			LogMessageInterval:    0xff,
		},
		ReceiveTimestamp:       ptpmsg.TimestampFromTime(testEpochTime + 500), // less ingressLatency
		RequestingPortIdentity: testClientID,
	}
}

func TestAnnounce(t *testing.T) {
	out := testInstance(0).NetworkUp(time.Unix(0, 0))
	var got ptpmsg.AnnounceMsg
	if err := got.UnmarshalBinary(out.Announce); err != nil {
		t.Fatal(err)
	}
	expect := ptpmsg.AnnounceMsg{
		Header: ptpmsg.Header{
			MajorSdoIDMessageType: 0x1b,
			Version:               0x02,
			MessageLength:         ptpmsg.AnnounceLength,
			DomainNumber:          2,
			FlagField:             uint16(ptpmsg.CurrentUTCOffsetValid | ptpmsg.PTPTimescale),
			SourcePortIdentity:    testPort,
			ControlField:          ptpmsg.ControlOther,
			LogMessageInterval:    1,
		},
		CurrentUTCOffset:     37,
		GrandmasterPriority1: 64,
		GrandmasterClockQuality: ptpmsg.ClockQuality{
			ClockClass:              ptpmsg.ClockClassDefault,
			ClockAccuracy:           ptpmsg.ClockAccuracyUnknown,
			OffsetScaledLogVariance: ptpmsg.OffsetScaledLogVarianceUnknown,
		},
		GrandmasterPriority2: 128,
		GrandmasterIdentity:  testClockID,
		TimeSource:           ptpmsg.TimeSourceInternalOscillator,
	}
	if !reflect.DeepEqual(got, expect) {
		t.Errorf("got  %+v\nwant %+v", got, expect)
	}
}

// sentMsg summarizes a message in an Output.
type sentMsg struct {
	Type ptpmsg.MessageType
	Seq  uint16
	TS   ptime.Time // preciseOriginTimestamp of a Follow_Up
}

func summarize(t *testing.T, out Output) []sentMsg {
	var msgs []sentMsg
	for _, b := range append([][]byte{out.Sync, out.FollowUp, out.Announce}, out.General...) {
		if b == nil {
			continue
		}
		var h ptpmsg.Header
		if _, err := binary.Decode(b, binary.BigEndian, &h); err != nil {
			t.Fatal(err)
		}
		m := sentMsg{Type: h.MessageType(), Seq: h.SequenceID}
		if m.Type == ptpmsg.MessageTypeFollowUp {
			var fu ptpmsg.FollowUpMsg
			if err := fu.UnmarshalBinary(b); err != nil {
				t.Fatal(err)
			}
			m.TS = fu.PreciseOriginTimestamp.Time()
		}
		msgs = append(msgs, m)
	}
	return msgs
}

// TestSchedule runs a sequence of events against one instance, with a Sync
// interval of 1 s and an Announce interval of 2 s.
func TestSchedule(t *testing.T) {
	inst := testInstance(1)
	t0 := time.Now()
	at := func(d time.Duration) time.Time { return t0.Add(d) }
	sync := func(seq uint16) sentMsg { return sentMsg{Type: ptpmsg.MessageTypeSync, Seq: seq} }
	announce := func(seq uint16) sentMsg { return sentMsg{Type: ptpmsg.MessageTypeAnnounce, Seq: seq} }
	followUp := func(seq uint16, ts ptime.Time) sentMsg {
		return sentMsg{Type: ptpmsg.MessageTypeFollowUp, Seq: seq, TS: ts + 250} // plus egressLatency
	}
	tests := []struct {
		name       string
		event      func() Output
		expect     []sentMsg
		expectNext time.Time
	}{
		{
			name:       "network up",
			event:      func() Output { return inst.NetworkUp(at(0)) },
			expect:     []sentMsg{announce(0)},
			expectNext: at(time.Second),
		},
		{
			name:       "first Sync",
			event:      func() Output { return inst.Tick(at(time.Second)) },
			expect:     []sentMsg{sync(0)},
			expectNext: at(2 * time.Second),
		},
		{
			name:       "timestamp",
			event:      func() Output { return inst.SyncTimestamp(0, testEpochTime) },
			expect:     []sentMsg{followUp(0, testEpochTime)},
			expectNext: at(2 * time.Second),
		},
		{
			name:       "Sync and Announce",
			event:      func() Output { return inst.Tick(at(2 * time.Second)) },
			expect:     []sentMsg{sync(1), announce(1)},
			expectNext: at(3 * time.Second),
		},
		{
			name:       "failed Sync",
			event:      func() Output { inst.SyncFailed(1); return Output{} },
			expectNext: at(3 * time.Second),
		},
		{
			name:       "Sync after a failed Sync",
			event:      func() Output { return inst.Tick(at(3 * time.Second)) },
			expect:     []sentMsg{sync(2)},
			expectNext: at(4 * time.Second),
		},
		{
			name:       "Sync skipped while one is outstanding",
			event:      func() Output { return inst.Tick(at(4 * time.Second)) },
			expect:     []sentMsg{announce(2)},
			expectNext: at(5 * time.Second),
		},
		{
			name:       "stale timestamp",
			event:      func() Output { return inst.SyncTimestamp(1, testEpochTime) },
			expectNext: at(5 * time.Second),
		},
		{
			name:       "late timestamp",
			event:      func() Output { return inst.SyncTimestamp(2, testEpochTime+3000) },
			expect:     []sentMsg{followUp(2, testEpochTime+3000)},
			expectNext: at(5 * time.Second),
		},
		{
			name:       "late Tick",
			event:      func() Output { return inst.Tick(at(7500 * time.Millisecond)) },
			expect:     []sentMsg{sync(3), announce(3)},
			expectNext: at(8 * time.Second),
		},
		{
			name:       "Tick before due",
			event:      func() Output { return inst.Tick(at(7900 * time.Millisecond)) },
			expectNext: at(8 * time.Second),
		},
		{
			name:  "network down",
			event: func() Output { inst.NetworkDown(); return Output{} },
		},
		{
			name:  "timestamp after network down",
			event: func() Output { return inst.SyncTimestamp(3, testEpochTime) },
		},
		{
			name:  "Tick while down",
			event: func() Output { return inst.Tick(at(20 * time.Second)) },
		},
		{
			name:       "network up again",
			event:      func() Output { return inst.NetworkUp(at(30 * time.Second)) },
			expect:     []sentMsg{announce(4)},
			expectNext: at(31 * time.Second),
		},
		{
			name:       "Sync sequence continues",
			event:      func() Output { return inst.Tick(at(31 * time.Second)) },
			expect:     []sentMsg{sync(4)},
			expectNext: at(32 * time.Second),
		},
		{
			name:       "Sync not sent",
			event:      func() Output { inst.SyncNotSent(4); return Output{} },
			expectNext: at(32 * time.Second),
		},
		{
			name:       "next Sync takes its sequenceId",
			event:      func() Output { return inst.Tick(at(32 * time.Second)) },
			expect:     []sentMsg{sync(4), announce(5)},
			expectNext: at(33 * time.Second),
		},
		{
			name:       "Announce not sent",
			event:      func() Output { inst.AnnounceNotSent(5); return Output{} },
			expectNext: at(33 * time.Second),
		},
		{
			name:       "next Announce takes its sequenceId",
			event:      func() Output { return inst.Tick(at(34 * time.Second)) },
			expect:     []sentMsg{announce(5)}, // Sync 4 still awaits its timestamp
			expectNext: at(35 * time.Second),
		},
	}
	for _, tc := range tests {
		got := summarize(t, tc.event())
		if !reflect.DeepEqual(got, tc.expect) {
			t.Errorf("%s:\ngot  %+v\nwant %+v", tc.name, got, tc.expect)
		}
		if next := inst.Next(); !next.Equal(tc.expectNext) {
			t.Errorf("%s: next %v, want %v", tc.name, next, tc.expectNext)
		}
	}
}

// TestInitialListen checks that with InitialListen the port waits in
// LISTENING, for 3.5 announce intervals of 2 s with the random part fixed
// at 0.5, before it first becomes master, but not when the network comes up
// again after that.
func TestInitialListen(t *testing.T) {
	cfg := testConfig(1)
	cfg.InitialListen, cfg.AnnounceReceiptTimeout = true, 3
	inst := NewInstance(cfg)
	inst.random = func() float64 { return 0.5 }
	t0 := time.Now()
	at := func(d time.Duration) time.Time { return t0.Add(d) }
	tests := []struct {
		name       string
		event      func() Output
		expect     []sentMsg
		expectNext time.Time
	}{
		{
			name:       "network up",
			event:      func() Output { return inst.NetworkUp(at(0)) },
			expectNext: at(7 * time.Second),
		},
		{
			name:       "Delay_Req while listening",
			event:      func() Output { return inst.EventMessage(delayReq(2), testEpochTime) },
			expectNext: at(7 * time.Second),
		},
		{
			name:       "Tick while listening",
			event:      func() Output { return inst.Tick(at(5 * time.Second)) },
			expectNext: at(7 * time.Second),
		},
		{
			name:  "network down while listening",
			event: func() Output { inst.NetworkDown(); return Output{} },
		},
		{
			name:       "listening starts afresh",
			event:      func() Output { return inst.NetworkUp(at(10 * time.Second)) },
			expectNext: at(17 * time.Second),
		},
		{
			name:       "master",
			event:      func() Output { return inst.Tick(at(17 * time.Second)) },
			expect:     []sentMsg{{Type: ptpmsg.MessageTypeAnnounce, Seq: 0}},
			expectNext: at(18 * time.Second),
		},
		{
			name:       "first Sync",
			event:      func() Output { return inst.Tick(at(18 * time.Second)) },
			expect:     []sentMsg{{Type: ptpmsg.MessageTypeSync, Seq: 0}},
			expectNext: at(19 * time.Second),
		},
		{
			name:  "network down",
			event: func() Output { inst.NetworkDown(); return Output{} },
		},
		{
			name:       "master again at once",
			event:      func() Output { return inst.NetworkUp(at(30 * time.Second)) },
			expect:     []sentMsg{{Type: ptpmsg.MessageTypeAnnounce, Seq: 1}},
			expectNext: at(31 * time.Second),
		},
	}
	for _, tc := range tests {
		got := summarize(t, tc.event())
		if !reflect.DeepEqual(got, tc.expect) {
			t.Errorf("%s:\ngot  %+v\nwant %+v", tc.name, got, tc.expect)
		}
		if next := inst.Next(); !next.Equal(tc.expectNext) {
			t.Errorf("%s: next %v, want %v", tc.name, next, tc.expectNext)
		}
	}
}

// announced returns the Announce that inst sends when the network next
// comes up.
func announced(t *testing.T, inst *Instance) ptpmsg.AnnounceMsg {
	t.Helper()
	inst.NetworkDown()
	var m ptpmsg.AnnounceMsg
	if err := m.UnmarshalBinary(inst.NetworkUp(time.Unix(0, 0)).Announce); err != nil {
		t.Fatal(err)
	}
	return m
}

// TestTimingMetadata runs metadata changes in order against one instance and
// checks what each Announce advertises.
func TestTimingMetadata(t *testing.T) {
	inst := testInstance(1)
	inSync := TimingMetadata{
		ClockQuality: ptpmsg.ClockQuality{
			ClockClass:              ptpmsg.ClockClassSyncPrimaryRef,
			ClockAccuracy:           ptpmsg.ClockAccuracyWithin100ns,
			OffsetScaledLogVariance: 0x4e5d,
		},
		TimeTraceable:      true,
		FrequencyTraceable: true,
		TimeSource:         ptpmsg.TimeSourceGNSS,
	}
	lostQuality := ptpmsg.ClockQuality{
		ClockClass:              ptpmsg.ClockClassDegradedA,
		ClockAccuracy:           ptpmsg.ClockAccuracyUnknown,
		OffsetScaledLogVariance: ptpmsg.OffsetScaledLogVarianceUnknown,
	}
	noSync := TimingMetadata{ClockQuality: lostQuality, TimeSource: ptpmsg.TimeSourceGNSS}
	holdover := TimingMetadata{
		ClockQuality:       ptpmsg.ClockQuality{ClockClass: ptpmsg.ClockClassHoldover, ClockAccuracy: ptpmsg.ClockAccuracyUnknown, OffsetScaledLogVariance: ptpmsg.OffsetScaledLogVarianceUnknown},
		FrequencyTraceable: true,
		TimeSource:         ptpmsg.TimeSourceGNSS,
	}
	untraceable := ptpmsg.CurrentUTCOffsetValid | ptpmsg.PTPTimescale
	traceable := untraceable | ptpmsg.TimeTraceable | ptpmsg.FrequencyTraceable
	initial := InitialTimingMetadata()
	tests := []struct {
		name          string
		event         func() bool // reports whether the metadata changed
		expectChanged bool
		expectQuality ptpmsg.ClockQuality
		expectFlags   ptpmsg.TimeFlags
		expectSource  ptpmsg.TimeSource
	}{
		{"initial", func() bool { return false }, false, initial.ClockQuality, untraceable, ptpmsg.TimeSourceInternalOscillator},
		{"source lost before any metadata", func() bool { inst.SourceLost(); return false }, false, initial.ClockQuality, untraceable, ptpmsg.TimeSourceInternalOscillator},
		{"in sync", func() bool { return inst.SetTimingMetadata(inSync) }, true, inSync.ClockQuality, traceable, ptpmsg.TimeSourceGNSS},
		{"in sync unchanged", func() bool { return inst.SetTimingMetadata(inSync) }, false, inSync.ClockQuality, traceable, ptpmsg.TimeSourceGNSS},
		{"source lost while traceable", func() bool { inst.SourceLost(); return false }, false, lostQuality, untraceable, ptpmsg.TimeSourceInternalOscillator},
		{"in sync again", func() bool { return inst.SetTimingMetadata(inSync) }, true, inSync.ClockQuality, traceable, ptpmsg.TimeSourceGNSS},
		{"lost sync", func() bool { return inst.SetTimingMetadata(noSync) }, true, lostQuality, untraceable, ptpmsg.TimeSourceGNSS},
		{"holdover", func() bool { return inst.SetTimingMetadata(holdover) }, true, holdover.ClockQuality, ptpmsg.CurrentUTCOffsetValid | ptpmsg.PTPTimescale | ptpmsg.FrequencyTraceable, ptpmsg.TimeSourceGNSS},
		{"source lost in holdover", func() bool { inst.SourceLost(); return false }, false, lostQuality, untraceable, ptpmsg.TimeSourceInternalOscillator},
	}
	for _, tc := range tests {
		if changed := tc.event(); changed != tc.expectChanged {
			t.Errorf("%s: changed %v, want %v", tc.name, changed, tc.expectChanged)
		}
		m := announced(t, inst)
		if m.GrandmasterClockQuality != tc.expectQuality {
			t.Errorf("%s: clockQuality %+v, want %+v", tc.name, m.GrandmasterClockQuality, tc.expectQuality)
		}
		if flags := m.TimeFlags(); flags != tc.expectFlags {
			t.Errorf("%s: flags %#x, want %#x", tc.name, flags, tc.expectFlags)
		}
		if m.TimeSource != tc.expectSource {
			t.Errorf("%s: timeSource %v, want %v", tc.name, m.TimeSource, tc.expectSource)
		}
		if m.CurrentUTCOffset != 37 {
			t.Errorf("%s: currentUtcOffset %d, want 37", tc.name, m.CurrentUTCOffset)
		}
	}
}

// TestContractViolations checks that misuse of an Instance panics.
func TestContractViolations(t *testing.T) {
	tests := []struct {
		name string
		f    func()
	}{
		{"log interval too large", func() {
			cfg := testConfig(1)
			cfg.LogAnnounceInterval = MaxLogInterval + 1
			NewInstance(cfg)
		}},
		{"log interval too small", func() {
			cfg := testConfig(1)
			cfg.LogSyncInterval = MinLogInterval - 1
			NewInstance(cfg)
		}},
		{"network up twice", func() {
			inst := testInstance(1)
			inst.NetworkUp(time.Unix(0, 0))
			inst.NetworkUp(time.Unix(1, 0))
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("no panic")
				}
			}()
			tc.f()
		})
	}
}
