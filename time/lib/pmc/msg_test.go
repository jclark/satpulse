package pmc

import (
	"reflect"
	"slices"
	"testing"

	"github.com/jclark/satpulse/time/lib/ptpmsg"
)

var header string = "\x0d\x12\x00\x3e\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x31\x4d\x00\x00\x00\x7f"
var body string = "\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff\x00\x00\x01\x00"
var tlv string = "\x00\x01\x00\x0a\xc0\x01"
var grandmaster_settings_np string = "\x06\x23\xff\xff\x00\x25\x1c\xa0"

var msg = header + body + tlv + grandmaster_settings_np

var gsmData = GrandmasterSettings{
	ClockQuality: ptpmsg.ClockQuality{
		ClockClass:              0x6,
		ClockAccuracy:           0x23,
		OffsetScaledLogVariance: 0xFFFF,
	},
	UTCOffset:  37,
	TimeFlags:  ptpmsg.CurrentUTCOffsetValid | ptpmsg.PTPTimescale | ptpmsg.TimeTraceable,
	TimeSource: 0xA0, // what is this?
}

const testPID = 12621

func TestGrandmasterSettings(t *testing.T) {
	prep := MsgPreparer{}
	prep.PortNumber = testPID
	gsm := NewMgmtSetMsg(gsmData)
	prep.PrepareMsg(gsm)
	bytes, err := gsm.MarshalBinary()
	if err != nil {
		t.Fatalf("first MarshalBinaryFailed: %v", err)
	}
	if len(msg) != len(bytes) {
		t.Fatalf("wrong length: got %d, want %d", len(bytes), len(msg))
	}
	for i := 0; i < len(msg); i++ {
		if msg[i] != bytes[i] {
			t.Errorf("wrong byte at %d: got %02x, want %02x\n", i, bytes[i], msg[i])
		}
	}
	gsm.SetLength(uint16(len(bytes)))

	m, err := UnmarshalMgmtMsg(bytes)
	if err != nil {
		t.Fatalf("UnmarshalMgmtMsg failed: %v", err)
	}

	gsm2, ok := m.(*GrandmasterSettingsMsg)
	if !ok {
		t.Fatalf("wrong type: got %T, want *GrandmasterSettingsMsg", m)
	}
	if gsm.V.Data != gsm2.V.Data {
		t.Fatalf("data not round tripped: got %v, want %v", gsm2.V.Data, gsm.V.Data)
	}
	if gsm.MgmtMsgPrefix != gsm2.MgmtMsgPrefix {
		t.Fatalf("fixed part not round tripped: got %v, want %v", gsm2.MgmtMsgPrefix, gsm.MgmtMsgPrefix)
	}
	bytes2, err := gsm2.MarshalBinary()
	if err != nil {
		t.Fatalf("second MarshalBinary failed: %v", err)
	}
	if !slices.Equal(bytes, bytes2) {
		t.Fatalf("got different bytes: got %v, want %v", bytes2, bytes)
	}
}

func TestGet(t *testing.T) {
	msg := NewMgmtGetMsg(MgmtID(0x2011))
	_, err := msg.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary failed: %v", err)
	}
}

func TestNullPTPMgmt(t *testing.T) {
	msg := NewMgmtSetMsg(NullPTPMgmt{})
	bytes, err := msg.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary failed: %v", err)
	}
	// + 2 is for the managementID
	if len(bytes) != SizeofMgmtMsgPrefix+2 {
		t.Fatalf("wrong length: got %d, want %d", len(bytes), SizeofMgmtMsgPrefix+2)
	}
	msg2, err := UnmarshalMgmtMsg(bytes)
	if err != nil {
		t.Fatalf("UnmarshalMgmtMsg failed: %v", err)
	}
	msg.SetLength(uint16(len(bytes)))
	if *msg2.Prefix() != msg.MgmtMsgPrefix {
		t.Fatalf("fixed part not round tripped: got %v, want %v", *msg2.Prefix(), msg.MgmtMsgPrefix)
	}
	ok, _ := msg2.(*NullPTPMgmtMsg)
	if ok == nil {
		t.Fatalf("wrong type: got %T, want *NullPTPMgmtMsg", msg2)
	}
}

// Get this by using strace when getting an unsupported MID 0x2011
// strace -xx -e recvfrom -v -s 10000
const errMsg = "\x0d\x02\x00\x3c\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\xe4\x5f\x01\xff\xfe\xdf\x44\x7d\x00\x00\x00\x00\x04\x7f\x00\x00\x00\x00\x00\x00\x00\x00\x48\x92\x00\x00\x02\x00\x00\x02\x00\x08\x00\x06\x20\x11\x00\x00\x00\x00"

func TestError(t *testing.T) {
	_, err := UnmarshalMgmtMsg([]byte(errMsg))
	if err != nil {
		t.Fatalf("UnmarshalMgmtMsg failed: %v", err)
	}
}

func TestUnmarshalMgmtPrefix(t *testing.T) {
	type result struct {
		Action     Action
		SequenceID uint16
		MgmtID     MgmtID
	}
	get := NewMgmtGetMsg(MIDGrandmasterSettings)
	get.SequenceID = 7
	getData, err := get.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name      string
		data      []byte
		expect    result
		expectErr bool
	}{
		{
			name:   "GET without dataField",
			data:   getData,
			expect: result{ActionGet, 7, MIDGrandmasterSettings},
		},
		{
			// linuxptp's pmc fills the dataField of a GET with zeros unless given -z
			name:   "GET with zero-filled dataField",
			data:   append(slices.Clone(getData), make([]byte, 8)...),
			expect: result{ActionGet, 7, MIDGrandmasterSettings},
		},
		{
			name:   "SET",
			data:   []byte(msg),
			expect: result{ActionSet, 0, MIDGrandmasterSettings},
		},
		{
			name:      "MANAGEMENT_ERROR_STATUS TLV",
			data:      []byte(errMsg),
			expectErr: true,
		},
		{
			name:      "truncated",
			data:      getData[:SizeofMgmtMsgPrefix],
			expectErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prefix, mid, err := UnmarshalMgmtPrefix(tc.data)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			got := result{prefix.ActionField, prefix.SequenceID, mid}
			if !reflect.DeepEqual(got, tc.expect) {
				t.Errorf("got  %+v\nwant %+v", got, tc.expect)
			}
		})
	}
}

func TestMgmtResponses(t *testing.T) {
	req := NewMgmtGetMsg(MIDGrandmasterSettings)
	req.SetMajorSdoID(1)
	req.DomainNumber = 3
	req.MinorSdoID = 2
	req.SequenceID = 42
	req.SourcePortIdentity = ptpmsg.PortIdentity{ClockIdentity: ptpmsg.ClockIdentity{1, 2, 3, 4, 5, 6, 7, 8}, PortNumber: testPID}
	src := ptpmsg.PortIdentity{ClockIdentity: ptpmsg.ClockIdentity{0xaa, 0xbb, 0xcc, 0xff, 0xfe, 0xdd, 0xee, 0xff}, PortNumber: 1}
	prefix := func(length uint16, tlvType TLVType) MgmtMsgPrefix {
		return MgmtMsgPrefix{
			Header: ptpmsg.Header{
				MajorSdoIDMessageType: 0x1d,
				Version:               0x12,
				MessageLength:         length,
				DomainNumber:          3,
				MinorSdoID:            2,
				SourcePortIdentity:    src,
				SequenceID:            42,
				LogMessageInterval:    0x7f,
			},
			TargetPortIdentity: req.SourcePortIdentity,
			ActionField:        ActionResponse,
			TLVType:            tlvType,
			TLVLength:          length - SizeofMgmtMsgPrefix,
		}
	}
	tests := []struct {
		name   string
		resp   MgmtMsg
		expect MgmtMsg
	}{
		{
			name: "GRANDMASTER_SETTINGS_NP",
			resp: NewMgmtResponseMsg(&req.MgmtMsgPrefix, src, gsmData),
			expect: &GrandmasterSettingsMsg{
				MgmtMsgPrefix: prefix(62, TLVTypeMgmt),
				V:             MgmtValue[GrandmasterSettings]{MIDGrandmasterSettings, gsmData},
			},
		},
		{
			name: "NO_SUCH_ID",
			resp: NewMgmtErrorResponseMsg(&req.MgmtMsgPrefix, src, MEIDNoSuchID, MgmtID(0x2011)),
			expect: &MgmtErrorStatusMsg{
				MgmtMsgPrefix: prefix(60, TLVTypeMgmtErrorStatus),
				V:             MgmtErrorStatus{MgmtErrorID: MEIDNoSuchID, MgmtID: 0x2011},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data, err := tc.resp.MarshalBinary()
			if err != nil {
				t.Fatalf("MarshalBinary failed: %v", err)
			}
			got, err := UnmarshalMgmtMsg(data)
			if err != nil {
				t.Fatalf("UnmarshalMgmtMsg failed: %v", err)
			}
			if !reflect.DeepEqual(got, tc.expect) {
				t.Errorf("got  %+v\nwant %+v", got, tc.expect)
			}
		})
	}
}
