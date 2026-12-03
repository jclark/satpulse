package ptp

import (
	"encoding/binary"
	"reflect"
	"testing"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
	"github.com/jclark/satpulse/time/lib/pmc"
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
		msg    []byte
		expect []ptpmsg.DelayRespMsg
	}{
		{"PTPv2.0", 0, delayReq(2), []ptpmsg.DelayRespMsg{delayResp(0x02, ptpmsg.ControlDelayResp)}},
		{"PTPv2.1", 1, delayReq(2), []ptpmsg.DelayRespMsg{delayResp(0x12, 0)}},
		{"other domain", 1, delayReq(3), nil},
		{"own port identity", 1, delayReqFrom(2, testPort), nil},
		{"unicast", 1, unicast(delayReq(2)), nil},
		{"not Delay_Req", 1, sync, nil},
		{"too short", 1, delayReq(2)[:40], nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out := testInstance(tc.minor).EventMessage(tc.msg, testEpochTime+1000)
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
			event:      func() Output { inst.AnnounceNotSent(); return Output{} },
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

// mgmtRequest returns a management request as a client would send it, with
// padLen zero bytes of dataField after the management ID.
func mgmtRequest(t *testing.T, msg pmc.MgmtMsg, action pmc.Action, padLen int) []byte {
	p := msg.Prefix()
	p.ActionField = action
	p.DomainNumber = 2
	p.SequenceID = 9
	p.SourcePortIdentity = testClientID
	data, err := msg.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, make([]byte, padLen)...)
	binary.BigEndian.PutUint16(data[2:4], uint16(len(data)))
	binary.BigEndian.PutUint16(data[pmc.SizeofMgmtMsgPrefix-2:], uint16(len(data)-pmc.SizeofMgmtMsgPrefix))
	return data
}

// TestManagement runs management requests in order against one instance.
func TestManagement(t *testing.T) {
	inst := testInstance(1)
	initial := InitialGrandmasterSettings()
	set := pmc.GrandmasterSettings{
		ClockQuality: ptpmsg.ClockQuality{
			ClockClass:              ptpmsg.ClockClassSyncPrimaryRef,
			ClockAccuracy:           ptpmsg.ClockAccuracyWithin100ns,
			OffsetScaledLogVariance: 0x4e5d,
		},
		UTCOffset: 35,
		TimeFlags: ptpmsg.PTPTimescale | ptpmsg.TimeTraceable | ptpmsg.FrequencyTraceable | ptpmsg.Leap61 |
			ptpmsg.SynchronizationUncertain | 0x80, // reserved bit
		TimeSource: ptpmsg.TimeSourceGNSS,
	}
	stored := set
	stored.UTCOffset = 37
	stored.TimeFlags = ptpmsg.CurrentUTCOffsetValid | ptpmsg.PTPTimescale | ptpmsg.TimeTraceable | ptpmsg.FrequencyTraceable
	getGSM := pmc.NewMgmtGetMsg(pmc.MIDGrandmasterSettings)
	tests := []struct {
		name          string
		req           []byte
		expect        func(req *pmc.MgmtMsgPrefix) pmc.MgmtMsg // nil for no reply
		expectChanged bool
	}{
		{
			name: "GET without dataField",
			req:  mgmtRequest(t, getGSM, pmc.ActionGet, 0),
			expect: func(req *pmc.MgmtMsgPrefix) pmc.MgmtMsg {
				return pmc.NewMgmtResponseMsg(req, testPort, initial)
			},
		},
		{
			name: "GET with zero-filled dataField",
			req:  mgmtRequest(t, getGSM, pmc.ActionGet, 8),
			expect: func(req *pmc.MgmtMsgPrefix) pmc.MgmtMsg {
				return pmc.NewMgmtResponseMsg(req, testPort, initial)
			},
		},
		{
			name: "SET",
			req:  mgmtRequest(t, pmc.NewMgmtSetMsg(set), pmc.ActionSet, 0),
			expect: func(req *pmc.MgmtMsgPrefix) pmc.MgmtMsg {
				return pmc.NewMgmtResponseMsg(req, testPort, stored)
			},
			expectChanged: true,
		},
		{
			name: "SET unchanged",
			req:  mgmtRequest(t, pmc.NewMgmtSetMsg(set), pmc.ActionSet, 0),
			expect: func(req *pmc.MgmtMsgPrefix) pmc.MgmtMsg {
				return pmc.NewMgmtResponseMsg(req, testPort, stored)
			},
		},
		{
			name: "GET after SET",
			req:  mgmtRequest(t, getGSM, pmc.ActionGet, 8),
			expect: func(req *pmc.MgmtMsgPrefix) pmc.MgmtMsg {
				return pmc.NewMgmtResponseMsg(req, testPort, stored)
			},
		},
		{
			name: "GET of other ID",
			req:  mgmtRequest(t, pmc.NewMgmtGetMsg(pmc.MIDDefaultDataSet), pmc.ActionGet, 20),
			expect: func(req *pmc.MgmtMsgPrefix) pmc.MgmtMsg {
				return pmc.NewMgmtErrorResponseMsg(req, testPort, pmc.MEIDNoSuchID, pmc.MIDDefaultDataSet)
			},
		},
		{
			name: "SET of other ID",
			req:  mgmtRequest(t, pmc.NewMgmtSetMsg(pmc.NullPTPMgmt{}), pmc.ActionSet, 0),
			expect: func(req *pmc.MgmtMsgPrefix) pmc.MgmtMsg {
				return pmc.NewMgmtErrorResponseMsg(req, testPort, pmc.MEIDNoSuchID, pmc.NullPTPMgmt{}.MgmtID())
			},
		},
		{
			name: "COMMAND",
			req:  mgmtRequest(t, getGSM, pmc.ActionCommand, 0),
			expect: func(req *pmc.MgmtMsgPrefix) pmc.MgmtMsg {
				return pmc.NewMgmtErrorResponseMsg(req, testPort, pmc.MEIDNotSupported, pmc.MIDGrandmasterSettings)
			},
		},
		{
			name: "RESPONSE",
			req:  mgmtRequest(t, getGSM, pmc.ActionResponse, 0),
		},
		{
			name: "SET for another domain",
			req:  inDomain(mgmtRequest(t, pmc.NewMgmtSetMsg(InitialGrandmasterSettings()), pmc.ActionSet, 0), 24),
		},
		{
			name: "SET for another clock",
			req:  targeted(mgmtRequest(t, pmc.NewMgmtSetMsg(InitialGrandmasterSettings()), pmc.ActionSet, 0), testClientID.ClockIdentity),
		},
		{
			name: "GET for this clock",
			req:  targeted(mgmtRequest(t, getGSM, pmc.ActionGet, 0), testClockID),
			expect: func(req *pmc.MgmtMsgPrefix) pmc.MgmtMsg {
				return pmc.NewMgmtResponseMsg(req, testPort, stored)
			},
		},
	}
	for _, tc := range tests {
		reply, changed, err := inst.Management(tc.req)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if changed != tc.expectChanged {
			t.Errorf("%s: changed %v, want %v", tc.name, changed, tc.expectChanged)
		}
		if tc.expect == nil {
			if reply != nil {
				t.Errorf("%s: unexpected reply", tc.name)
			}
			continue
		}
		got, err := pmc.UnmarshalMgmtMsg(reply)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		req, _, err := pmc.UnmarshalMgmtPrefix(tc.req)
		if err != nil {
			t.Fatal(err)
		}
		expect := roundTrip(t, tc.expect(req))
		if !reflect.DeepEqual(got, expect) {
			t.Errorf("%s:\ngot  %+v\nwant %+v", tc.name, got, expect)
		}
	}
	if gs := inst.GrandmasterSettings(); gs != stored {
		t.Errorf("settings %+v, want %+v", gs, stored)
	}
}

// targeted returns req with its target clockIdentity set to id.
func targeted(req []byte, id ptpmsg.ClockIdentity) []byte {
	copy(req[ptpmsg.HeaderLength:], id[:])
	return req
}

// inDomain returns req with its domainNumber set to d.
func inDomain(req []byte, d uint8) []byte {
	req[4] = d
	return req
}

func TestManagementMalformed(t *testing.T) {
	set := func(t *testing.T) []byte {
		return mgmtRequest(t, pmc.NewMgmtSetMsg(InitialGrandmasterSettings()), pmc.ActionSet, 0)
	}
	tests := []struct {
		name   string
		modify func(b []byte) []byte
	}{
		{"messageLength beyond the data", func(b []byte) []byte { return b[:len(b)-1] }},
		{"TLV beyond messageLength", func(b []byte) []byte {
			binary.BigEndian.PutUint16(b[pmc.SizeofMgmtMsgPrefix-2:], uint16(len(b)))
			return b
		}},
		{"SET whose TLV holds only the management ID", func(b []byte) []byte {
			binary.BigEndian.PutUint16(b[pmc.SizeofMgmtMsgPrefix-2:], 2)
			return b
		}},
		{"not a management message", func(b []byte) []byte {
			b[0] = b[0]&0xf0 | byte(ptpmsg.MessageTypeSync)
			return b
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inst := testInstance(1)
			reply, changed, err := inst.Management(tc.modify(set(t)))
			if err == nil {
				t.Fatalf("expected error, got reply %v changed %v", reply, changed)
			}
			if gs := inst.GrandmasterSettings(); gs != InitialGrandmasterSettings() {
				t.Errorf("settings changed to %+v", gs)
			}
		})
	}
}

// roundTrip marshals and unmarshals msg, which fills in its length fields.
func roundTrip(t *testing.T, msg pmc.MgmtMsg) pmc.MgmtMsg {
	data, err := msg.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	m, err := pmc.UnmarshalMgmtMsg(data)
	if err != nil {
		t.Fatal(err)
	}
	return m
}
