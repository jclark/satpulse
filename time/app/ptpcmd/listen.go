//go:build linux

package ptpcmd

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
	"github.com/jclark/satpulse/time/lib/ptpmsg"
	"github.com/jclark/satpulse/time/lib/sockts"
)

// ptpGroup is the multicast group of all PTP messages but the peer delay
// messages, which go to pdelayGroup (IEEE 1588-2019 Table C.1).
var (
	ptpGroup    = netip.MustParseAddr("224.0.1.129")
	pdelayGroup = netip.MustParseAddr("224.0.0.107")
)

const (
	eventPort   = 319
	generalPort = 320
)

// rxMsg is a PTP message received.
type rxMsg struct {
	Interface string     `json:"interface"`
	T         time.Time  `json:"t"`                  // when it was read
	Timestamp ptime.Time `json:"timestamp,omitzero"` // hardware RX timestamp
	Port      int        `json:"port"`
	Source    string     `json:"source"`
	Header    *rxHeader  `json:"header,omitempty"`
	Data      *string    `json:"data,omitempty"`           // hex, if too short for a header
	TSError   string     `json:"timestampError,omitempty"` // why the RX timestamp could not be read
	err       error
}

// listen shows the PTP messages multicast to the event and general ports
// until ctx is done.
func listen(ctx context.Context, v flagVars, out printer) error {
	if v.hwtstamp {
		if err := enableHW(v.iface); err != nil {
			return err
		}
	}
	var conns []*sockts.RxConn
	var ports []int
	for _, group := range []netip.Addr{ptpGroup, pdelayGroup} {
		for _, port := range []int{eventPort, generalPort} {
			c, err := sockts.ListenRx(v.iface, group, port)
			if err != nil {
				for _, c := range conns {
					c.Close()
				}
				return err
			}
			conns = append(conns, c)
			ports = append(ports, port)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	// Closing the sockets is what interrupts a blocked Read.
	context.AfterFunc(ctx, func() {
		for _, c := range conns {
			c.Close()
		}
	})
	msgs := make(chan rxMsg)
	for i, c := range conns {
		port := ports[i]
		wg.Go(func() { readMsgs(ctx, c, v.iface, port, msgs) })
	}
	n := 0
	for {
		select {
		case <-ctx.Done():
			if n == 0 {
				return noDataError{msg: "no PTP messages received"}
			}
			return nil
		case m := <-msgs:
			if m.err != nil {
				return m.err
			}
			if err := out.print(m); err != nil {
				return err
			}
			n++
		}
	}
}

// readMsgs passes each datagram received on c to msgs, until ctx is done or
// a read fails.
func readMsgs(ctx context.Context, c *sockts.RxConn, ifname string, port int, msgs chan<- rxMsg) {
	buf := make([]byte, 1500)
	for {
		n, ts, from, err := c.Read(buf)
		if ctx.Err() != nil {
			return
		}
		m := rxMsg{Interface: ifname, T: time.Now().UTC(), Timestamp: ts, Port: port, Source: from.String()}
		if errors.Is(err, sockts.ErrBadTimestamp) {
			m.TSError = err.Error()
			err = nil
		}
		if err != nil && !errors.Is(err, sockts.ErrNoTimestamp) {
			m.err = fmt.Errorf("reading port %d: %w", port, err)
		} else {
			m.decode(buf[:n])
		}
		select {
		case msgs <- m:
		case <-ctx.Done():
			return
		}
		if m.err != nil {
			return
		}
	}
}

// rxHeader is the fields of a message's header that identify it.
type rxHeader struct {
	MessageType        string         `json:"messageType"`
	VersionPTP         uint8          `json:"versionPTP"`
	MinorVersionPTP    uint8          `json:"minorVersionPTP"`
	DomainNumber       uint8          `json:"domainNumber"`
	MajorSdoID         uint8          `json:"majorSdoId"`
	MinorSdoID         uint8          `json:"minorSdoId"`
	SourcePortIdentity rxPortIdentity `json:"sourcePortIdentity"`
	SequenceID         uint16         `json:"sequenceId"`
}

type rxPortIdentity struct {
	ClockIdentity ptpmsg.ClockIdentity `json:"clockIdentity"`
	PortNumber    uint16               `json:"portNumber"`
}

func (m *rxMsg) decode(b []byte) {
	if len(b) < ptpmsg.HeaderLength {
		data := hex.EncodeToString(b)
		m.Data = &data
		return
	}
	var h ptpmsg.Header
	if err := binary.Read(bytes.NewReader(b), binary.BigEndian, &h); err != nil {
		panic(err) // b is long enough for a header
	}
	m.Header = &rxHeader{
		MessageType:     messageTypeName(h.MessageType()),
		VersionPTP:      h.MajorVersion(),
		MinorVersionPTP: h.MinorVersion(),
		DomainNumber:    h.DomainNumber,
		MajorSdoID:      h.MajorSdoID(),
		MinorSdoID:      h.MinorSdoID,
		SourcePortIdentity: rxPortIdentity{
			ClockIdentity: h.SourcePortIdentity.ClockIdentity,
			PortNumber:    h.SourcePortIdentity.PortNumber,
		},
		SequenceID: h.SequenceID,
	}
}

var messageTypeNames = map[ptpmsg.MessageType]string{
	ptpmsg.MessageTypeSync:               "Sync",
	ptpmsg.MessageTypeDelayReq:           "Delay_Req",
	ptpmsg.MessageTypePdelayReq:          "Pdelay_Req",
	ptpmsg.MessageTypePdelayResp:         "Pdelay_Resp",
	ptpmsg.MessageTypeFollowUp:           "Follow_Up",
	ptpmsg.MessageTypeDelayResp:          "Delay_Resp",
	ptpmsg.MessageTypePdelayRespFollowUp: "Pdelay_Resp_Follow_Up",
	ptpmsg.MessageTypeAnnounce:           "Announce",
	ptpmsg.MessageTypeSignaling:          "Signaling",
	ptpmsg.MessageTypeMgmt:               "Management",
}

func messageTypeName(mt ptpmsg.MessageType) string {
	if s, ok := messageTypeNames[mt]; ok {
		return s
	}
	return fmt.Sprintf("0x%X", uint8(mt))
}

func (m rxMsg) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s port=%d source=%s", m.T.Format("15:04:05.000000000"), m.Port, m.Source)
	if m.Timestamp != 0 {
		fmt.Fprintf(&b, " timestamp=%s", m.Timestamp)
	}
	if m.TSError != "" {
		fmt.Fprintf(&b, " timestampError=%q", m.TSError)
	}
	if h := m.Header; h != nil {
		fmt.Fprintf(&b, " %s version=%d.%d domainNumber=%d sdoId=%d/%d sourcePortIdentity=%s/%d sequenceId=%d",
			h.MessageType, h.VersionPTP, h.MinorVersionPTP, h.DomainNumber, h.MajorSdoID, h.MinorSdoID,
			h.SourcePortIdentity.ClockIdentity, h.SourcePortIdentity.PortNumber, h.SequenceID)
	} else {
		fmt.Fprintf(&b, " data=%s", *m.Data)
	}
	return b.String()
}

// enableHW enables hardware timestamping on ifname as the PTP server does.
func enableHW(ifname string) error {
	return sockts.EnableHW(ifname, sockts.RxFilterPTPv2Event, sockts.RxFilterPTPv2L4Event)
}
