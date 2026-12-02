package ptpmsg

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

// SetMessageType sets the messageType in the low nibble of the first octet.
func (h *Header) SetMessageType(mt MessageType) {
	h.MajorSdoIDMessageType &^= 0x0f
	h.MajorSdoIDMessageType |= uint8(mt) & 0x0f
}

// SetMajorSdoID sets the majorSdoId in the high nibble of the first octet.
func (h *Header) SetMajorSdoID(id uint8) {
	h.MajorSdoIDMessageType &^= 0xf0
	h.MajorSdoIDMessageType |= id << 4
}

type MessageType uint8

const (
	MessageTypeMgmt MessageType = 0xD
)

type Control uint8

const (
	ControlMgmt Control = 0x4
)
