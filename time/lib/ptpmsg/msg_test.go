package ptpmsg

import (
	"encoding"
	"encoding/binary"
	"reflect"
	"testing"
)

func TestMessageSizes(t *testing.T) {
	tests := []struct {
		name   string
		v      any
		expect int
	}{
		{"Header", Header{}, HeaderLength},
		{"Timestamp", Timestamp{}, 10},
		{"SyncMsg", SyncMsg{}, SyncLength},
		{"DelayReqMsg", DelayReqMsg{}, DelayReqLength},
		{"FollowUpMsg", FollowUpMsg{}, FollowUpLength},
		{"DelayRespMsg", DelayRespMsg{}, DelayRespLength},
		{"AnnounceMsg", AnnounceMsg{}, AnnounceLength},
		{"PdelayReqMsg", PdelayReqMsg{}, PdelayReqLength},
		{"PdelayRespMsg", PdelayRespMsg{}, PdelayRespLength},
		{"PdelayRespFollowUpMsg", PdelayRespFollowUpMsg{}, PdelayRespFollowUpLength},
		{"SignalingMsg", SignalingMsg{}, SignalingLength},
	}
	for _, tc := range tests {
		if got := binary.Size(tc.v); got != tc.expect {
			t.Errorf("%s: binary.Size = %d, want %d", tc.name, got, tc.expect)
		}
	}
}

type wireMsg interface {
	encoding.BinaryMarshaler
	encoding.BinaryUnmarshaler
}

var (
	testSrc  = PortIdentity{ClockIdentity: ClockIdentity{0x01, 0x02, 0x03, 0xff, 0xfe, 0x04, 0x05, 0x06}, PortNumber: 1}
	testSrcB = []byte{0x01, 0x02, 0x03, 0xff, 0xfe, 0x04, 0x05, 0x06, 0x00, 0x01}
)

// TestWireFormat checks each message against its bytes as sent with PTP
// minor version 0, which uses the controlField values of Table 41, and
// minor version 1, which sends controlField 0.
func TestWireFormat(t *testing.T) {
	tests := []struct {
		name   string
		ctrl0  byte // controlField for minor version 0
		build  func(minor uint8) wireMsg
		expect func(version, ctrl byte) []byte
	}{
		{
			name:  "Sync",
			ctrl0: 0x00,
			build: func(minor uint8) wireMsg {
				var m SyncMsg
				m.Init(MessageTypeSync, minor, SyncLength)
				m.SetMajorSdoID(1)
				m.DomainNumber = 24
				m.MinorSdoID = 2
				m.FlagField = FlagTwoStep
				m.SourcePortIdentity = testSrc
				m.SequenceID = 0x1234
				m.SetLogMessageInterval(-3)
				return &m
			},
			expect: func(version, ctrl byte) []byte {
				return cat([]byte{
					0x10, version, 0x00, 0x2c, // majorSdoId 1, Sync, length 44
					24, 2, 0x02, 0x00, // domain 24, minorSdoId 2, twoStepFlag
					0, 0, 0, 0, 0, 0, 0, 0, // correctionField
					0, 0, 0, 0, // messageTypeSpecific
				}, testSrcB, []byte{
					0x12, 0x34, ctrl, 0xfd, // sequenceId, controlField, logMessageInterval -3
					0, 0, 0, 0, 0, 0, 0, 0, 0, 0, // originTimestamp
				})
			},
		},
		{
			name:  "Follow_Up",
			ctrl0: 0x02,
			build: func(minor uint8) wireMsg {
				var m FollowUpMsg
				m.Init(MessageTypeFollowUp, minor, FollowUpLength)
				m.SourcePortIdentity = testSrc
				m.SequenceID = 7
				m.PreciseOriginTimestamp = Timestamp{SecondsLSB: 0x67000001, Nanoseconds: 0x12345678}
				return &m
			},
			expect: func(version, ctrl byte) []byte {
				return cat([]byte{
					0x08, version, 0x00, 0x2c,
					0, 0, 0x00, 0x00,
					0, 0, 0, 0, 0, 0, 0, 0,
					0, 0, 0, 0,
				}, testSrcB, []byte{
					0x00, 0x07, ctrl, 0x00,
					0x00, 0x00, 0x67, 0x00, 0x00, 0x01, 0x12, 0x34, 0x56, 0x78,
				})
			},
		},
		{
			name:  "Delay_Resp",
			ctrl0: 0x03,
			build: func(minor uint8) wireMsg {
				var m DelayRespMsg
				m.Init(MessageTypeDelayResp, minor, DelayRespLength)
				m.DomainNumber = 4
				m.CorrectionField = 0x10000
				m.SourcePortIdentity = testSrc
				m.SequenceID = 99
				m.ReceiveTimestamp = Timestamp{SecondsLSB: 0x67000002, Nanoseconds: 500}
				m.RequestingPortIdentity = PortIdentity{ClockIdentity: ClockIdentity{0xaa, 0xbb, 0xcc, 0xff, 0xfe, 0xdd, 0xee, 0xff}, PortNumber: 2}
				return &m
			},
			expect: func(version, ctrl byte) []byte {
				return cat([]byte{
					0x09, version, 0x00, 0x36,
					4, 0, 0x00, 0x00,
					0, 0, 0, 0, 0, 0x01, 0, 0,
					0, 0, 0, 0,
				}, testSrcB, []byte{
					0x00, 0x63, ctrl, 0x00,
					0x00, 0x00, 0x67, 0x00, 0x00, 0x02, 0x00, 0x00, 0x01, 0xf4,
					0xaa, 0xbb, 0xcc, 0xff, 0xfe, 0xdd, 0xee, 0xff, 0x00, 0x02,
				})
			},
		},
		{
			name:  "Announce",
			ctrl0: 0x05,
			build: func(minor uint8) wireMsg {
				var m AnnounceMsg
				m.Init(MessageTypeAnnounce, minor, AnnounceLength)
				m.SetTimeFlags(CurrentUTCOffsetValid | PTPTimescale | TimeTraceable | FrequencyTraceable)
				m.SourcePortIdentity = testSrc
				m.SequenceID = 42
				m.SetLogMessageInterval(1)
				m.CurrentUTCOffset = 37
				m.GrandmasterPriority1 = 128
				m.GrandmasterClockQuality = ClockQuality{
					ClockClass:              ClockClassSyncPrimaryRef,
					ClockAccuracy:           ClockAccuracyWithin250ns,
					OffsetScaledLogVariance: OffsetScaledLogVarianceUnknown,
				}
				m.GrandmasterPriority2 = 128
				m.GrandmasterIdentity = testSrc.ClockIdentity
				m.TimeSource = TimeSourceGNSS
				return &m
			},
			expect: func(version, ctrl byte) []byte {
				return cat([]byte{
					0x0b, version, 0x00, 0x40,
					0, 0, 0x00, 0x3c, // flagField octet 1: UTC offset valid, PTP timescale, traceable
					0, 0, 0, 0, 0, 0, 0, 0,
					0, 0, 0, 0,
				}, testSrcB, []byte{
					0x00, 0x2a, ctrl, 0x01,
					0, 0, 0, 0, 0, 0, 0, 0, 0, 0, // originTimestamp
					0x00, 0x25, 0x00, // currentUtcOffset 37, reserved
					128, 0x06, 0x22, 0xff, 0xff, 128, // priority1, clockQuality, priority2
				}, testSrcB[:8], []byte{
					0x00, 0x00, 0x20, // stepsRemoved 0, timeSource GNSS
				})
			},
		},
		{
			name:  "Pdelay_Resp",
			ctrl0: 0x05,
			build: func(minor uint8) wireMsg {
				var m PdelayRespMsg
				m.Init(MessageTypePdelayResp, minor, PdelayRespLength)
				m.FlagField = FlagTwoStep
				m.SourcePortIdentity = testSrc
				m.SequenceID = 3
				m.SetLogMessageInterval(0x7f)
				m.RequestReceiptTimestamp = Timestamp{SecondsLSB: 0x67000003, Nanoseconds: 1}
				m.RequestingPortIdentity = PortIdentity{ClockIdentity: ClockIdentity{0xaa, 0xbb, 0xcc, 0xff, 0xfe, 0xdd, 0xee, 0xff}, PortNumber: 2}
				return &m
			},
			expect: func(version, ctrl byte) []byte {
				return cat([]byte{
					0x03, version, 0x00, 0x36,
					0, 0, 0x02, 0x00,
					0, 0, 0, 0, 0, 0, 0, 0,
					0, 0, 0, 0,
				}, testSrcB, []byte{
					0x00, 0x03, ctrl, 0x7f,
					0x00, 0x00, 0x67, 0x00, 0x00, 0x03, 0x00, 0x00, 0x00, 0x01,
					0xaa, 0xbb, 0xcc, 0xff, 0xfe, 0xdd, 0xee, 0xff, 0x00, 0x02,
				})
			},
		},
	}
	for _, tc := range tests {
		for _, v := range []struct {
			minor, version, ctrl byte
		}{
			{0, 0x02, tc.ctrl0},
			{1, 0x12, 0x00},
		} {
			m := tc.build(v.minor)
			got, err := m.MarshalBinary()
			if err != nil {
				t.Fatalf("%s minor %d: %v", tc.name, v.minor, err)
			}
			if expect := tc.expect(v.version, v.ctrl); !reflect.DeepEqual(got, expect) {
				t.Errorf("%s minor %d:\ngot  %x\nwant %x", tc.name, v.minor, got, expect)
			}
			rt := reflect.New(reflect.TypeOf(m).Elem()).Interface().(wireMsg)
			if err := rt.UnmarshalBinary(got); err != nil {
				t.Fatalf("%s minor %d: %v", tc.name, v.minor, err)
			}
			if !reflect.DeepEqual(rt, m) {
				t.Errorf("%s minor %d: round trip\ngot  %+v\nwant %+v", tc.name, v.minor, rt, m)
			}
		}
	}
}

func cat(bs ...[]byte) []byte {
	var r []byte
	for _, b := range bs {
		r = append(r, b...)
	}
	return r
}

func TestUnmarshalDelayReq(t *testing.T) {
	var req DelayReqMsg
	req.Init(MessageTypeDelayReq, 0, DelayReqLength)
	req.SequenceID = 55
	req.SourcePortIdentity = testSrc
	raw, err := req.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	withVersion := func(version byte) []byte {
		b := cat(raw)
		b[1] = version
		return b
	}
	withPadTLV := func(version byte) []byte {
		b := cat(withVersion(version), []byte{0x80, 0x08, 0x00, 0x02, 0x00, 0x00})
		binary.BigEndian.PutUint16(b[2:4], uint16(len(b)))
		return b
	}
	expect := func(version byte, length uint16) *DelayReqMsg {
		m := req
		m.Version = version
		m.MessageLength = length
		return &m
	}
	tests := []struct {
		name      string
		data      []byte
		expect    *DelayReqMsg
		expectErr bool
	}{
		{name: "PTPv2.0", data: raw, expect: &req},
		{name: "PTPv2.1 with PAD TLV", data: withPadTLV(0x12), expect: expect(0x12, 50)},
		{name: "PTPv2.2 with PAD TLV", data: withPadTLV(0x22), expect: expect(0x22, 50)},
		{name: "PTPv1", data: withVersion(0x01), expectErr: true},
		{name: "Sync", data: cat([]byte{byte(MessageTypeSync)}, raw[1:]), expectErr: true},
		{name: "truncated", data: raw[:20], expectErr: true},
		{name: "messageLength beyond datagram", data: withPadTLV(0x12)[:DelayReqLength], expectErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := UnmarshalDelayReq(tc.data)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.expect) {
				t.Errorf("got  %+v\nwant %+v", got, tc.expect)
			}
		})
	}
}
