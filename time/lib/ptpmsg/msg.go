package ptpmsg

import (
	"bytes"
	"encoding/binary"
	"fmt"
)

const VersionMajor = 2

// Lengths in octets of the common header and of each message up to the end
// of its fixed fields, which is where any TLVs start.
const (
	HeaderLength             = 34
	SyncLength               = 44
	DelayReqLength           = 44
	PdelayReqLength          = 54
	PdelayRespLength         = 54
	FollowUpLength           = 44
	DelayRespLength          = 54
	PdelayRespFollowUpLength = 54
	AnnounceLength           = 64
	SignalingLength          = 44
)

// FlagField bits in the first octet (high byte of the big-endian uint16).
// The second octet (low byte) holds TimeFlags.
const (
	FlagTwoStep uint16 = 0x0200 // bit 1 of first octet
	FlagUnicast uint16 = 0x0400 // bit 2 of first octet
)

type Header struct {
	MajorSdoIDMessageType uint8
	Version               uint8
	MessageLength         uint16
	DomainNumber          uint8
	MinorSdoID            uint8
	FlagField             uint16
	CorrectionField       uint64
	MessageTypeSpecific   uint32
	SourcePortIdentity    PortIdentity
	SequenceID            uint16
	ControlField          Control
	LogMessageInterval    uint8
}

// MessageType returns the messageType in the low nibble of the first octet.
func (h *Header) MessageType() MessageType {
	return MessageType(h.MajorSdoIDMessageType & 0x0f)
}

// SetMessageType sets the messageType in the low nibble of the first octet.
func (h *Header) SetMessageType(mt MessageType) {
	h.MajorSdoIDMessageType &^= 0x0f
	h.MajorSdoIDMessageType |= uint8(mt) & 0x0f
}

// MajorSdoID returns the majorSdoId in the high nibble of the first octet.
func (h *Header) MajorSdoID() uint8 {
	return h.MajorSdoIDMessageType >> 4
}

// SetMajorSdoID sets the majorSdoId in the high nibble of the first octet.
func (h *Header) SetMajorSdoID(id uint8) {
	h.MajorSdoIDMessageType &^= 0xf0
	h.MajorSdoIDMessageType |= id << 4
}

// MajorVersion returns versionPTP, the low nibble of the version octet.
func (h *Header) MajorVersion() uint8 {
	return h.Version & 0x0f
}

// MinorVersion returns minorVersionPTP, the high nibble of the version octet.
func (h *Header) MinorVersion() uint8 {
	return h.Version >> 4
}

// SetVersion sets the version octet to PTP version 2 with the given minor version.
func (h *Header) SetVersion(minor uint8) {
	h.Version = (minor << 4) | VersionMajor
}

// TimeFlags returns the time flags in the second octet of flagField.
func (h *Header) TimeFlags() TimeFlags {
	return TimeFlags(h.FlagField & 0x00ff)
}

// SetTimeFlags sets the time flags in the second octet of flagField.
func (h *Header) SetTimeFlags(tf TimeFlags) {
	h.FlagField = (h.FlagField & 0xff00) | uint16(tf)
}

// SetLogMessageInterval sets logMessageInterval, encoding v as two's complement.
func (h *Header) SetLogMessageInterval(v int8) {
	h.LogMessageInterval = uint8(v)
}

// Init sets the message type, version byte, message length, and controlField
// for the given PTP minor version: with 0 (PTPv2.0), controlField has the
// value for mt in Table 41 of IEEE 1588-2019; with 1 (PTPv2.1), it is 0.
func (h *Header) Init(mt MessageType, minorVersion uint8, length uint16) {
	h.SetMessageType(mt)
	h.SetVersion(minorVersion)
	h.MessageLength = length
	if minorVersion == 0 {
		h.ControlField = controlForMessageType(mt)
	} else {
		h.ControlField = 0
	}
}

type MessageType uint8

const (
	MessageTypeSync               MessageType = 0x0
	MessageTypeDelayReq           MessageType = 0x1
	MessageTypePdelayReq          MessageType = 0x2
	MessageTypePdelayResp         MessageType = 0x3
	MessageTypeFollowUp           MessageType = 0x8
	MessageTypeDelayResp          MessageType = 0x9
	MessageTypePdelayRespFollowUp MessageType = 0xA
	MessageTypeAnnounce           MessageType = 0xB
	MessageTypeSignaling          MessageType = 0xC
	MessageTypeMgmt               MessageType = 0xD
)

type Control uint8

const (
	ControlSync      Control = 0x0
	ControlDelayReq  Control = 0x1
	ControlFollowUp  Control = 0x2
	ControlDelayResp Control = 0x3
	ControlMgmt      Control = 0x4
	ControlOther     Control = 0x5
)

// controlForMessageType returns the controlField value for mt in Table 41
// of IEEE 1588-2019.
func controlForMessageType(mt MessageType) Control {
	switch mt {
	case MessageTypeSync:
		return ControlSync
	case MessageTypeDelayReq:
		return ControlDelayReq
	case MessageTypeFollowUp:
		return ControlFollowUp
	case MessageTypeDelayResp:
		return ControlDelayResp
	case MessageTypeMgmt:
		return ControlMgmt
	default:
		return ControlOther
	}
}

// SyncMsg is a Sync message.
type SyncMsg struct {
	Header
	OriginTimestamp Timestamp
}

func (m *SyncMsg) MarshalBinary() ([]byte, error) {
	return marshalStruct(m, SyncLength)
}

func (m *SyncMsg) UnmarshalBinary(data []byte) error {
	return unmarshalStruct(data, m, SyncLength)
}

// DelayReqMsg is a Delay_Req message.
type DelayReqMsg struct {
	Header
	OriginTimestamp Timestamp
}

func (m *DelayReqMsg) MarshalBinary() ([]byte, error) {
	return marshalStruct(m, DelayReqLength)
}

func (m *DelayReqMsg) UnmarshalBinary(data []byte) error {
	return unmarshalStruct(data, m, DelayReqLength)
}

// FollowUpMsg is a Follow_Up message.
type FollowUpMsg struct {
	Header
	PreciseOriginTimestamp Timestamp
}

func (m *FollowUpMsg) MarshalBinary() ([]byte, error) {
	return marshalStruct(m, FollowUpLength)
}

func (m *FollowUpMsg) UnmarshalBinary(data []byte) error {
	return unmarshalStruct(data, m, FollowUpLength)
}

// DelayRespMsg is a Delay_Resp message.
type DelayRespMsg struct {
	Header
	ReceiveTimestamp       Timestamp
	RequestingPortIdentity PortIdentity
}

func (m *DelayRespMsg) MarshalBinary() ([]byte, error) {
	return marshalStruct(m, DelayRespLength)
}

func (m *DelayRespMsg) UnmarshalBinary(data []byte) error {
	return unmarshalStruct(data, m, DelayRespLength)
}

// AnnounceMsg is an Announce message.
type AnnounceMsg struct {
	Header
	OriginTimestamp         Timestamp
	CurrentUTCOffset        int16
	Reserved                uint8
	GrandmasterPriority1    uint8
	GrandmasterClockQuality ClockQuality
	GrandmasterPriority2    uint8
	GrandmasterIdentity     ClockIdentity
	StepsRemoved            uint16
	TimeSource              TimeSource
}

func (m *AnnounceMsg) MarshalBinary() ([]byte, error) {
	return marshalStruct(m, AnnounceLength)
}

func (m *AnnounceMsg) UnmarshalBinary(data []byte) error {
	return unmarshalStruct(data, m, AnnounceLength)
}

// PdelayReqMsg is a Pdelay_Req message.
type PdelayReqMsg struct {
	Header
	OriginTimestamp Timestamp
	Reserved        [10]byte
}

func (m *PdelayReqMsg) MarshalBinary() ([]byte, error) {
	return marshalStruct(m, PdelayReqLength)
}

func (m *PdelayReqMsg) UnmarshalBinary(data []byte) error {
	return unmarshalStruct(data, m, PdelayReqLength)
}

// PdelayRespMsg is a Pdelay_Resp message.
type PdelayRespMsg struct {
	Header
	RequestReceiptTimestamp Timestamp
	RequestingPortIdentity  PortIdentity
}

func (m *PdelayRespMsg) MarshalBinary() ([]byte, error) {
	return marshalStruct(m, PdelayRespLength)
}

func (m *PdelayRespMsg) UnmarshalBinary(data []byte) error {
	return unmarshalStruct(data, m, PdelayRespLength)
}

// PdelayRespFollowUpMsg is a Pdelay_Resp_Follow_Up message.
type PdelayRespFollowUpMsg struct {
	Header
	ResponseOriginTimestamp Timestamp
	RequestingPortIdentity  PortIdentity
}

func (m *PdelayRespFollowUpMsg) MarshalBinary() ([]byte, error) {
	return marshalStruct(m, PdelayRespFollowUpLength)
}

func (m *PdelayRespFollowUpMsg) UnmarshalBinary(data []byte) error {
	return unmarshalStruct(data, m, PdelayRespFollowUpLength)
}

// SignalingMsg is the fixed part of a Signaling message, which precedes its
// TLVs.
type SignalingMsg struct {
	Header
	TargetPortIdentity PortIdentity
}

func (m *SignalingMsg) MarshalBinary() ([]byte, error) {
	return marshalStruct(m, SignalingLength)
}

func (m *SignalingMsg) UnmarshalBinary(data []byte) error {
	return unmarshalStruct(data, m, SignalingLength)
}

func marshalStruct(v any, size int) ([]byte, error) {
	buf := bytes.NewBuffer(make([]byte, 0, size))
	if err := binary.Write(buf, binary.BigEndian, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// unmarshalStruct decodes the fixed fields of a message from the first
// minLen octets of data, leaving any TLVs that follow undecoded and
// messageLength unchecked.
func unmarshalStruct(data []byte, v any, minLen int) error {
	if len(data) < minLen {
		return fmt.Errorf("PTP message too short: got %d bytes, need at least %d", len(data), minLen)
	}
	r := bytes.NewReader(data[:minLen])
	return binary.Read(r, binary.BigEndian, v)
}

// UnmarshalDelayReq parses a Delay_Req message, accepting any PTPv2 minor
// version and ignoring trailing TLVs or bytes beyond the fixed 44-byte body.
func UnmarshalDelayReq(data []byte) (*DelayReqMsg, error) {
	if len(data) < DelayReqLength {
		return nil, fmt.Errorf("Delay_Req too short: %d bytes", len(data))
	}
	var m DelayReqMsg
	if err := m.UnmarshalBinary(data); err != nil {
		return nil, err
	}
	if m.MajorVersion() != VersionMajor {
		return nil, fmt.Errorf("unsupported PTP major version %d", m.MajorVersion())
	}
	if m.MessageType() != MessageTypeDelayReq {
		return nil, fmt.Errorf("unexpected PTP message type 0x%x", m.MessageType())
	}
	if int(m.MessageLength) < DelayReqLength || int(m.MessageLength) > len(data) {
		return nil, fmt.Errorf("invalid Delay_Req messageLength %d for %d-byte datagram", m.MessageLength, len(data))
	}
	return &m, nil
}
