//go:build linux

package ptpcmd

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
	"github.com/jclark/satpulse/time/internal/txts"
	"github.com/jclark/satpulse/time/lib/ptpmsg"
	"github.com/jclark/satpulse/time/lib/sockts"
)

const (
	// syncLogInterval is the logMessageInterval of the test Syncs: one
	// every 1/8 s.
	syncLogInterval = -3
	syncInterval    = time.Second >> -syncLogInterval

	// txTimeout is how long to wait for a test Sync's TX timestamp.
	txTimeout = time.Second
)

// testClockIDExt is the 2 octets after the MAC in the clockIdentity of the
// test Syncs, "TS".
var testClockIDExt = [2]byte{0x54, 0x53}

// syncResult reports a test Sync.
type syncResult struct {
	Interface    string     `json:"interface"`
	SequenceID   uint16     `json:"sequenceId"`
	MinorVersion uint8      `json:"minorVersionPTP"`
	Timestamp    ptime.Time `json:"timestamp,omitzero"` // hardware TX timestamp
	Delay        float64    `json:"delay,omitzero"`     // seconds from send to TX timestamp
	Err          string     `json:"error,omitempty"`
}

// syncSummary summarizes the test Syncs of one PTP minor version.
type syncSummary struct {
	Interface    string  `json:"interface"`
	MinorVersion uint8   `json:"minorVersionPTP"`
	Sent         int     `json:"sent"`
	Timestamped  int     `json:"timestamped"`
	MinDelay     float64 `json:"minDelay,omitzero"`
	MedianDelay  float64 `json:"medianDelay,omitzero"`
	MaxDelay     float64 `json:"maxDelay,omitzero"`
	ExplicitKeys *bool   `json:"explicitKeys,omitempty"` // nil if not known
	delays       []time.Duration
}

// keysConn records whether the kernel took explicit TX timestamp keys,
// which only the Sender's goroutine may ask its Conn.
type keysConn struct {
	*sockts.TxConn
	counterKeys *atomic.Bool // set once a send has fallen back to the socket's counter
}

// syncTest enables hardware timestamping on the interface and sends test
// Syncs until ctx is done, each after the previous one's TX timestamp has
// arrived or timed out, and then waits for the last one's. Unless a PTP minor version is given, the Syncs
// alternate between PTPv2.0 and PTPv2.1, so that the summary shows whether
// the hardware timestamps each.
func syncTest(ctx context.Context, lg *slog.Logger, v flagVars, out printer) error {
	if err := enableHW(v.iface); err != nil {
		return err
	}
	iface, err := net.InterfaceByName(v.iface)
	if err != nil {
		return err
	}
	clockID, err := ptpmsg.ClockIdentityFromNUI(iface.HardwareAddr, testClockIDExt)
	if err != nil {
		return fmt.Errorf("clockIdentity from %s: %w", v.iface, err)
	}
	var counterKeys atomic.Bool
	dial := func() (txts.Conn, error) {
		c, err := sockts.DialTx(v.iface, netip.AddrPortFrom(ptpGroup, eventPort))
		if err != nil {
			return nil, err
		}
		return keysConn{TxConn: c, counterKeys: &counterKeys}, nil
	}
	conn, err := dial()
	if err != nil {
		return err
	}
	sender := txts.NewSender(conn, dial, txTimeout, lg)
	events := make(chan txts.Event)
	// The sender outlives ctx, so that the last Sync is reported.
	sctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	wg.Go(func() { sender.Run(sctx, events) })
	ticker := time.NewTicker(syncInterval)
	defer ticker.Stop()
	versions := []uint8{0, 1}
	if v.minorVersion >= 0 {
		versions = []uint8{uint8(v.minorVersion)}
	}
	sums := make([]syncSummary, len(versions))
	for i, mv := range versions {
		sums[i] = syncSummary{Interface: v.iface, MinorVersion: mv}
	}
	for seq := uint16(0); ; seq++ {
		sum := &sums[int(seq)%len(sums)]
		b, err := testSync(sum.MinorVersion, clockID, seq).MarshalBinary()
		if err != nil {
			return err
		}
		sent := time.Now()
		if !sender.Send(seq, b) {
			panic("txts.Sender queue full with no Sync outstanding")
		}
		ev := <-events
		res := syncResult{Interface: v.iface, SequenceID: seq, MinorVersion: sum.MinorVersion}
		if ev.Err != nil {
			res.Err = ev.Err.Error()
		} else {
			d := time.Since(sent)
			res.Timestamp, res.Delay = ev.TS, d.Seconds()
			sum.delays = append(sum.delays, d)
		}
		if !ev.NotSent {
			sum.Sent++
		}
		if err := out.print(res); err != nil {
			return err
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			return finishSync(sums, &counterKeys, out)
		}
	}
}

func testSync(minorVersion uint8, clockID ptpmsg.ClockIdentity, seq uint16) *ptpmsg.SyncMsg {
	var m ptpmsg.SyncMsg
	m.Init(ptpmsg.MessageTypeSync, minorVersion, ptpmsg.SyncLength)
	m.FlagField = ptpmsg.FlagTwoStep
	m.SourcePortIdentity = ptpmsg.PortIdentity{ClockIdentity: clockID, PortNumber: 1}
	m.SequenceID = seq
	m.SetLogMessageInterval(syncLogInterval)
	return &m
}

// finishSync shows a summary for each PTP minor version.
func finishSync(sums []syncSummary, counterKeys *atomic.Bool, out printer) error {
	// The kernel's support for explicit keys is known once a Sync has been
	// sent, or once a send has fallen back to the socket's counter.
	sent := 0
	for _, sum := range sums {
		sent += sum.Sent
	}
	var explicit *bool
	if sent > 0 || counterKeys.Load() {
		explicit = new(!counterKeys.Load())
	}
	timestamped := 0
	for _, sum := range sums {
		sum.Timestamped = len(sum.delays)
		sum.ExplicitKeys = explicit
		if len(sum.delays) > 0 {
			slices.Sort(sum.delays)
			sum.MinDelay = sum.delays[0].Seconds()
			sum.MedianDelay = sum.delays[len(sum.delays)/2].Seconds()
			sum.MaxDelay = sum.delays[len(sum.delays)-1].Seconds()
		}
		if err := out.print(sum); err != nil {
			return err
		}
		timestamped += sum.Timestamped
	}
	if timestamped == 0 {
		return noDataError{msg: "no TX timestamps received"}
	}
	return nil
}

func (c keysConn) Send(b []byte, key uint32) (uint32, error) {
	k, err := c.TxConn.Send(b, key)
	if !c.TxConn.ExplicitKeys() {
		c.counterKeys.Store(true)
	}
	return k, err
}

func (r syncResult) String() string {
	if r.Err != "" {
		return fmt.Sprintf("sequenceId=%d version=2.%d error=%q", r.SequenceID, r.MinorVersion, r.Err)
	}
	return fmt.Sprintf("sequenceId=%d version=2.%d timestamp=%s delay=%s", r.SequenceID, r.MinorVersion, r.Timestamp, formatDelay(r.Delay))
}

func (s syncSummary) String() string {
	str := fmt.Sprintf("version=2.%d sent=%d timestamped=%d", s.MinorVersion, s.Sent, s.Timestamped)
	if s.ExplicitKeys != nil {
		keys := "explicit"
		if !*s.ExplicitKeys {
			keys = "socket counter"
		}
		str += " keys=" + keys
	}
	if s.Timestamped > 0 {
		str += fmt.Sprintf(" delay min=%s median=%s max=%s",
			formatDelay(s.MinDelay), formatDelay(s.MedianDelay), formatDelay(s.MaxDelay))
	}
	return str
}

func formatDelay(sec float64) string {
	return time.Duration(sec * float64(time.Second)).Round(time.Microsecond).String()
}
