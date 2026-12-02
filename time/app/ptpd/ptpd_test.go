package ptpd

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
	"github.com/jclark/satpulse/time/lib/pmc"
	"github.com/jclark/satpulse/time/lib/ptpmsg"
	"github.com/jclark/satpulse/time/phc"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

const cm4Flags = phc.DriverNoPTPv21 | phc.DriverSlowTxTS

func TestResolve(t *testing.T) {
	const full = `
[serial]
speed = 9600
[phc]
interface = "eth0"
pin = 0
[log]
verbose = true
[ptp]
domainNumber = 24
majorSdoId = 1
minorSdoId = 2
priority1 = 64
priority2 = 100
clockIdentity = "001122.fffe.334455"
[ptp.server]
udsAddress = "/var/run/ptp4l"
logSyncInterval = -1
logAnnounceInterval = 0
logMinDelayReqInterval = -1
ingressLatency = 420
egressLatency = 180
`
	fullResolved := func(minor uint8, minorReason string, txTimeout time.Duration, txReason string) *ResolvedConfig {
		return &ResolvedConfig{
			Interface:              "eth0",
			UDSAddress:             "/var/run/ptp4l",
			PTPMinorVersion:        minor,
			PTPMinorVersionReason:  minorReason,
			DomainNumber:           24,
			MajorSdoID:             1,
			MinorSdoID:             2,
			Priority1:              64,
			Priority2:              100,
			ClockIdentity:          ptpmsg.ClockIdentity{0x00, 0x11, 0x22, 0xff, 0xfe, 0x33, 0x44, 0x55},
			LogSyncInterval:        -1,
			LogAnnounceInterval:    0,
			LogMinDelayReqInterval: -1,
			SyncInterval:           500 * time.Millisecond,
			AnnounceInterval:       time.Second,
			TxTimestampTimeout:     txTimeout,
			TxTimeoutReason:        txReason,
			IngressLatency:         420,
			EgressLatency:          180,
		}
	}
	const minimal = "[phc]\ninterface = \"eth0\"\n[ptp.server]\nudsAddress = \"/var/run/ptp4l\"\n"
	mac := []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	tests := []struct {
		name      string
		toml      string
		flags     phc.DriverFlags
		expect    *ResolvedConfig
		expectErr bool
	}{
		{
			name:   "CM4/CM5 defaults",
			toml:   full,
			flags:  cm4Flags,
			expect: fullResolved(0, "hardware does not timestamp PTPv2.1", 100*time.Millisecond, "hardware has slow TX timestamps"),
		},
		{
			name:   "generic defaults",
			toml:   full,
			expect: fullResolved(1, "default", 10*time.Millisecond, "default"),
		},
		{
			name:   "configured over hardware defaults",
			toml:   full + "ptpMinorVersion = 1\ntxTimestampTimeout = 0.2\n",
			flags:  cm4Flags,
			expect: fullResolved(1, "configured", 200*time.Millisecond, "configured"),
		},
		{
			name: "minimal",
			toml: minimal,
			expect: &ResolvedConfig{
				Interface:             "eth0",
				UDSAddress:            "/var/run/ptp4l",
				PTPMinorVersion:       1,
				PTPMinorVersionReason: "default",
				Priority1:             128,
				Priority2:             128,
				ClockIdentity:         ptpmsg.ClockIdentity{0xaa, 0xbb, 0xcc, 0xff, 0xfe, 0xdd, 0xee, 0xff},
				LogAnnounceInterval:   1,
				SyncInterval:          time.Second,
				AnnounceInterval:      2 * time.Second,
				TxTimestampTimeout:    10 * time.Millisecond,
				TxTimeoutReason:       "default",
			},
		},
		{
			name: "zero clockIdentity derives from MAC",
			toml: "[phc]\ninterface = \"eth0\"\n[ptp]\nclockIdentity = \"000000.0000.000000\"\nserver.udsAddress = \"/var/run/ptp4l\"\n",
			expect: &ResolvedConfig{
				Interface:             "eth0",
				UDSAddress:            "/var/run/ptp4l",
				PTPMinorVersion:       1,
				PTPMinorVersionReason: "default",
				Priority1:             128,
				Priority2:             128,
				ClockIdentity:         ptpmsg.ClockIdentity{0xaa, 0xbb, 0xcc, 0xff, 0xfe, 0xdd, 0xee, 0xff},
				LogAnnounceInterval:   1,
				SyncInterval:          time.Second,
				AnnounceInterval:      2 * time.Second,
				TxTimestampTimeout:    10 * time.Millisecond,
				TxTimeoutReason:       "default",
			},
		},
		{name: "unknown key in ptp", toml: minimal + "[ptp]\nbogus = 1\n", expectErr: true},
		{name: "unknown key in ptp.server", toml: minimal + "bogus = 1\n", expectErr: true},
		{name: "colon-separated clockIdentity", toml: minimal + "[ptp]\nclockIdentity = \"00:11:22:ff:fe:33:44:55\"\n", expectErr: true},
		{name: "missing interface", toml: "[ptp.server]\nudsAddress = \"/var/run/ptp4l\"\n", expectErr: true},
		{name: "missing udsAddress", toml: "[phc]\ninterface = \"eth0\"\n", expectErr: true},
		{name: "ptp4l and server", toml: minimal + "[ptp]\nptp4l.udsAddress = \"/var/run/ptp4l\"\n", expectErr: true},
		{name: "ptpMinorVersion 2", toml: minimal + "ptpMinorVersion = 2\n", expectErr: true},
		{name: "majorSdoId 16", toml: minimal + "[ptp]\nmajorSdoId = 16\n", expectErr: true},
		{name: "txTimestampTimeout not below sync interval", toml: minimal + "logSyncInterval = -2\ntxTimestampTimeout = 0.25\n", expectErr: true},
		{name: "CM4/CM5 default timeout not below sync interval", toml: minimal + "logSyncInterval = -4\n", flags: cm4Flags, expectErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ReadFileConfig(strings.NewReader(tc.toml))
			var res *ResolvedConfig
			if err == nil {
				res, err = cfg.Resolve(tc.flags, mac)
			}
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(res, tc.expect) {
				t.Errorf("got  %+v\nwant %+v", res, tc.expect)
			}
		})
	}
}

var (
	testClockID   = ptpmsg.ClockIdentity{0x01, 0x02, 0x03, 0xff, 0xfe, 0x04, 0x05, 0x06}
	testPort      = ptpmsg.PortIdentity{ClockIdentity: testClockID, PortNumber: 1}
	testClientID  = ptpmsg.PortIdentity{ClockIdentity: ptpmsg.ClockIdentity{0xaa, 0xbb, 0xcc, 0xff, 0xfe, 0xdd, 0xee, 0xff}, PortNumber: 3}
	testEpochTime = ptime.Time(1796100000 * 1_000_000_000)
)

func testServer(minor uint8) *Server {
	return NewServer(ResolvedConfig{
		PTPMinorVersion:        minor,
		DomainNumber:           2,
		MajorSdoID:             1,
		Priority1:              64,
		Priority2:              128,
		ClockIdentity:          testClockID,
		LogSyncInterval:        0,
		LogAnnounceInterval:    1,
		LogMinDelayReqInterval: -1,
		SyncInterval:           time.Second,
		AnnounceInterval:       2 * time.Second,
		TxTimestampTimeout:     10 * time.Millisecond,
		IngressLatency:         500,
		EgressLatency:          250,
	}, testLogger())
}

func TestBuildDelayResp(t *testing.T) {
	var req ptpmsg.DelayReqMsg
	req.Init(ptpmsg.MessageTypeDelayReq, 1, ptpmsg.DelayReqLength)
	req.SetMajorSdoID(1)
	req.DomainNumber = 2
	req.CorrectionField = 0x12340000
	req.SequenceID = 77
	req.SourcePortIdentity = testClientID
	tests := []struct {
		minor  uint8
		expect ptpmsg.DelayRespMsg
	}{
		{0, delayResp(0x02, ptpmsg.ControlDelayResp)},
		{1, delayResp(0x12, 0)},
	}
	for _, tc := range tests {
		data, err := testServer(tc.minor).buildDelayResp(&req, testEpochTime+1000)
		if err != nil {
			t.Fatal(err)
		}
		var got ptpmsg.DelayRespMsg
		if err := got.UnmarshalBinary(data); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, tc.expect) {
			t.Errorf("minor %d:\ngot  %+v\nwant %+v", tc.minor, got, tc.expect)
		}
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

func TestBuildAnnounce(t *testing.T) {
	srv := testServer(0)
	data, err := srv.buildAnnounce(5, srv.GrandmasterSettings())
	if err != nil {
		t.Fatal(err)
	}
	var got ptpmsg.AnnounceMsg
	if err := got.UnmarshalBinary(data); err != nil {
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
			SequenceID:            5,
			ControlField:          ptpmsg.ControlOther,
			LogMessageInterval:    1,
		},
		CurrentUTCOffset:     37,
		GrandmasterPriority1: 64,
		GrandmasterClockQuality: ptpmsg.ClockQuality{
			ClockClass:              ptpmsg.ClockClassDegradedA,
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

// mgmtRequest returns a management request as a client would send it, with
// padLen zero bytes of dataField after the management ID.
func mgmtRequest(t *testing.T, msg pmc.MgmtMsg, action pmc.Action, padLen int) []byte {
	p := msg.Prefix()
	p.ActionField = action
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

// TestHandleMgmt runs management requests in order against one server.
func TestHandleMgmt(t *testing.T) {
	srv := testServer(1)
	initial := InitialGrandmasterSettings()
	set := pmc.GrandmasterSettings{
		ClockQuality: ptpmsg.ClockQuality{
			ClockClass:              ptpmsg.ClockClassSyncPrimaryRef,
			ClockAccuracy:           ptpmsg.ClockAccuracyWithin100ns,
			OffsetScaledLogVariance: 0x4e5d,
		},
		UTCOffset:  35,
		TimeFlags:  ptpmsg.PTPTimescale | ptpmsg.TimeTraceable | ptpmsg.FrequencyTraceable | ptpmsg.Leap61,
		TimeSource: ptpmsg.TimeSourceGNSS,
	}
	stored := set
	stored.UTCOffset = 37
	stored.TimeFlags = ptpmsg.CurrentUTCOffsetValid | ptpmsg.PTPTimescale | ptpmsg.TimeTraceable | ptpmsg.FrequencyTraceable
	getGSM := pmc.NewMgmtGetMsg(pmc.MIDGrandmasterSettings)
	tests := []struct {
		name   string
		req    []byte
		expect func(req *pmc.MgmtMsgPrefix) pmc.MgmtMsg // nil for no reply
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
	}
	for _, tc := range tests {
		reply, err := srv.HandleMgmt(tc.req)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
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

type fakeEventRx struct {
	ch     chan fakeRxPacket
	closed chan struct{}
	once   sync.Once
}

type fakeRxPacket struct {
	data []byte
	ts   ptime.Time
}

func (f *fakeEventRx) Read(b []byte) (int, ptime.Time, netip.AddrPort, error) {
	select {
	case pkt := <-f.ch:
		return copy(b, pkt.data), pkt.ts, netip.AddrPort{}, nil
	case <-f.closed:
		return 0, 0, netip.AddrPort{}, net.ErrClosed
	}
}

func (f *fakeEventRx) Close() error {
	f.once.Do(func() { close(f.closed) })
	return nil
}

// fakeSyncTx timestamps the nth Sync at testEpochTime + n s, except that the
// Sync numbered failOn gets no timestamp.
type fakeSyncTx struct {
	mu     sync.Mutex
	n      int
	failOn int
}

func (f *fakeSyncTx) WriteTimestamped(_ context.Context, _ []byte, _ time.Duration) (ptime.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	if f.n == f.failOn {
		return 0, errors.New("timed out")
	}
	return testEpochTime.Add(time.Duration(f.n) * time.Second), nil
}

func (*fakeSyncTx) Close() error { return nil }

type fakeGeneralTx struct {
	mu   sync.Mutex
	sent [][]byte
}

func (f *fakeGeneralTx) Write(b []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, slices.Clone(b))
	return len(b), nil
}

func (*fakeGeneralTx) Close() error { return nil }

// sentMsg summarizes a message sent on the general socket.
type sentMsg struct {
	Type ptpmsg.MessageType
	Seq  uint16
	TS   ptime.Time // preciseOriginTimestamp or receiveTimestamp
}

func TestServerRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := testServer(1)
		rx := &fakeEventRx{ch: make(chan fakeRxPacket, 2), closed: make(chan struct{})}
		gen := &fakeGeneralTx{}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.RunNet(ctx, rx, &fakeSyncTx{failOn: 2}, gen)
		}()
		var req ptpmsg.DelayReqMsg
		req.Init(ptpmsg.MessageTypeDelayReq, 1, ptpmsg.DelayReqLength)
		req.SetMajorSdoID(1)
		req.DomainNumber = 2
		req.SequenceID = 11
		req.SourcePortIdentity = testClientID
		data, _ := req.MarshalBinary()
		rx.ch <- fakeRxPacket{data, testEpochTime + 1000}
		req.DomainNumber = 99
		data, _ = req.MarshalBinary()
		rx.ch <- fakeRxPacket{data, testEpochTime + 2000}
		time.Sleep(3100 * time.Millisecond)
		synctest.Wait()
		cancel()
		<-done
		var got []sentMsg
		for _, b := range gen.sent {
			var h ptpmsg.Header
			if err := binary.Read(strings.NewReader(string(b)), binary.BigEndian, &h); err != nil {
				t.Fatal(err)
			}
			m := sentMsg{Type: h.MessageType(), Seq: h.SequenceID}
			switch m.Type {
			case ptpmsg.MessageTypeFollowUp:
				var fu ptpmsg.FollowUpMsg
				_ = fu.UnmarshalBinary(b)
				m.TS = fu.PreciseOriginTimestamp.Time()
			case ptpmsg.MessageTypeDelayResp:
				var dr ptpmsg.DelayRespMsg
				_ = dr.UnmarshalBinary(b)
				m.TS = dr.ReceiveTimestamp.Time()
			}
			got = append(got, m)
		}
		slices.SortFunc(got, func(a, b sentMsg) int {
			return cmp.Or(cmp.Compare(a.Type, b.Type), cmp.Compare(a.Seq, b.Seq))
		})
		// Syncs at 1, 2 and 3 s; the second has no timestamp, so has no
		// Follow_Up. Announces at 0 and 2 s. The Delay_Req in another domain
		// gets no Delay_Resp.
		expect := []sentMsg{
			{ptpmsg.MessageTypeFollowUp, 0, testEpochTime.Add(time.Second + 250)},
			{ptpmsg.MessageTypeFollowUp, 2, testEpochTime.Add(3*time.Second + 250)},
			{ptpmsg.MessageTypeDelayResp, 11, testEpochTime + 500},
			{ptpmsg.MessageTypeAnnounce, 0, 0},
			{ptpmsg.MessageTypeAnnounce, 1, 0},
		}
		if !reflect.DeepEqual(got, expect) {
			t.Errorf("got  %+v\nwant %+v", got, expect)
		}

		// Simulate carrier returning: a second RunNet on the same Server must
		// continue the Sync and Announce sequence numbers rather than resetting to 0.
		rx2 := &fakeEventRx{ch: make(chan fakeRxPacket, 1), closed: make(chan struct{})}
		gen2 := &fakeGeneralTx{}
		ctx2, cancel2 := context.WithCancel(t.Context())
		done2 := make(chan struct{})
		go func() {
			defer close(done2)
			srv.RunNet(ctx2, rx2, &fakeSyncTx{}, gen2)
		}()
		time.Sleep(1100 * time.Millisecond)
		synctest.Wait()
		cancel2()
		<-done2
		var got2 []sentMsg
		for _, b := range gen2.sent {
			var h ptpmsg.Header
			if err := binary.Read(strings.NewReader(string(b)), binary.BigEndian, &h); err != nil {
				t.Fatal(err)
			}
			got2 = append(got2, sentMsg{Type: h.MessageType(), Seq: h.SequenceID})
		}
		slices.SortFunc(got2, func(a, b sentMsg) int {
			return cmp.Or(cmp.Compare(a.Type, b.Type), cmp.Compare(a.Seq, b.Seq))
		})
		expect2 := []sentMsg{
			{ptpmsg.MessageTypeFollowUp, 3, 0},
			{ptpmsg.MessageTypeAnnounce, 2, 0},
		}
		if !reflect.DeepEqual(got2, expect2) {
			t.Errorf("after restart:\ngot  %+v\nwant %+v", got2, expect2)
		}
	})
}
