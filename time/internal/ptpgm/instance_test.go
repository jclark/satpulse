package ptpgm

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
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
	"github.com/jclark/satpulse/time/internal/txts"
	"github.com/jclark/satpulse/time/lib/ptp"
	"github.com/jclark/satpulse/time/lib/ptpmsg"
)

var (
	testClockID   = ptpmsg.ClockIdentity{0x01, 0x02, 0x03, 0xff, 0xfe, 0x04, 0x05, 0x06}
	testClientID  = ptpmsg.PortIdentity{ClockIdentity: ptpmsg.ClockIdentity{0xaa, 0xbb, 0xcc, 0xff, 0xfe, 0xdd, 0xee, 0xff}, PortNumber: 3}
	testEpochTime = ptime.Time(1796100000 * 1_000_000_000)
)

type fakeEventRx struct {
	ch     chan fakeRxPacket
	closed chan struct{}
	once   sync.Once
}

type fakeRxPacket struct {
	data []byte
	ts   ptime.Time
}

func newFakeEventRx() *fakeEventRx {
	return &fakeEventRx{ch: make(chan fakeRxPacket, 2), closed: make(chan struct{})}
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

// fakeTxConn is a txts.Conn that timestamps the nth Sync at
// testEpochTime + n s, except that the Sync numbered failOn gets no
// timestamp.
type fakeTxConn struct {
	mu     sync.Mutex
	n      int
	failOn int
	ready  chan fakeTxTimestamp
	queue  []fakeTxTimestamp
	closed bool
}

type fakeTxTimestamp struct {
	key uint32
	ts  ptime.Time
}

func newFakeTxConn(failOn int) *fakeTxConn {
	return &fakeTxConn{failOn: failOn, ready: make(chan fakeTxTimestamp, 4)}
}

func (f *fakeTxConn) Send(_ []byte, key uint32) (uint32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	if f.n != f.failOn {
		f.ready <- fakeTxTimestamp{key: key, ts: testEpochTime.Add(time.Duration(f.n) * time.Second)}
	}
	return key, nil
}

func (f *fakeTxConn) ExplicitKeys() bool { return true }

func (f *fakeTxConn) TimestampAvailable(timeout time.Duration) bool {
	select {
	case r := <-f.ready:
		f.mu.Lock()
		f.queue = append(f.queue, r)
		f.mu.Unlock()
		return true
	case <-time.After(timeout):
		return false
	}
}

func (f *fakeTxConn) ReadTimestamp() (ptime.Time, uint32, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queue) == 0 {
		return 0, 0, false, nil
	}
	r := f.queue[0]
	f.queue = f.queue[1:]
	return r.ts, r.key, true, nil
}

func (f *fakeTxConn) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

// noReopenTx is the ReopenTx of a test network. A fakeTxConn has explicit
// keys, so it is never reopened.
func noReopenTx() (txts.Conn, error) { return nil, errors.New("not reopened") }

// fakeGeneralTx records the messages written. If block is set, each Write
// blocks until Close; if gate is set, each Write waits until gate is closed.
type fakeGeneralTx struct {
	mu       sync.Mutex
	block    bool
	gate     chan struct{}
	closedCh chan struct{}
	sent     [][]byte
	closed   bool
}

func newFakeGeneralTx(block bool) *fakeGeneralTx {
	return &fakeGeneralTx{block: block, closedCh: make(chan struct{})}
}

func (f *fakeGeneralTx) Write(b []byte) (int, error) {
	if f.block {
		<-f.closedCh
		return 0, net.ErrClosed
	}
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-f.closedCh:
			return 0, net.ErrClosed
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, slices.Clone(b))
	return len(b), nil
}

func (f *fakeGeneralTx) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.closed {
		close(f.closedCh)
	}
	f.closed = true
	return nil
}

func (f *fakeGeneralTx) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

// fakeListener is an in-memory net.Listener for the timing metadata
// socket, which accepts the connections sent on conns.
type fakeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newFakeListener() *fakeListener {
	return &fakeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (f *fakeListener) Accept() (net.Conn, error) {
	select {
	case c := <-f.conns:
		return c, nil
	case <-f.closed:
		return nil, net.ErrClosed
	}
}

func (f *fakeListener) Close() error {
	f.once.Do(func() { close(f.closed) })
	return nil
}

func (f *fakeListener) Addr() net.Addr { return &net.UnixAddr{Name: "server", Net: "unix"} }

// connect returns the GNSS end of a new connection that f accepts.
func (f *fakeListener) connect() net.Conn {
	client, server := net.Pipe()
	f.conns <- server
	return client
}

// sentMsg summarizes a message sent on the general socket.
type sentMsg struct {
	Type ptpmsg.MessageType
	Seq  uint16
	TS   ptime.Time // preciseOriginTimestamp or receiveTimestamp
}

func summarize(t *testing.T, sent [][]byte) []sentMsg {
	var got []sentMsg
	for _, b := range sent {
		var h ptpmsg.Header
		if _, err := binary.Decode(b, binary.BigEndian, &h); err != nil {
			t.Fatal(err)
		}
		m := sentMsg{Type: h.MessageType(), Seq: h.SequenceID}
		switch m.Type {
		case ptpmsg.MessageTypeFollowUp:
			var fu ptpmsg.FollowUpMsg
			if err := fu.UnmarshalBinary(b); err != nil {
				t.Fatal(err)
			}
			m.TS = fu.PreciseOriginTimestamp.Time()
		case ptpmsg.MessageTypeDelayResp:
			var dr ptpmsg.DelayRespMsg
			if err := dr.UnmarshalBinary(b); err != nil {
				t.Fatal(err)
			}
			m.TS = dr.ReceiveTimestamp.Time()
		}
		got = append(got, m)
	}
	slices.SortFunc(got, func(a, b sentMsg) int {
		return cmp.Or(cmp.Compare(a.Type, b.Type), cmp.Compare(a.Seq, b.Seq))
	})
	return got
}

// netEvent sends ev to the worker and waits until it has been handled.
func netEvent(netCh chan<- NetEvent, n *Net) {
	done := make(chan struct{})
	netCh <- NetEvent{Net: n, Done: done}
	<-done
}

func TestInstanceWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inst := ptp.NewInstance(ptp.Config{
			ClockIdentity:          testClockID,
			DomainNumber:           2,
			MajorSdoID:             1,
			Priority1:              128,
			Priority2:              128,
			PTPMinorVersion:        1,
			LogAnnounceInterval:    1,
			LogMinDelayReqInterval: -1,
			IngressLatency:         500,
			EgressLatency:          250,
		})
		md := newFakeListener()
		netCh := make(chan NetEvent)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			InstanceWorker(ctx, inst, md, netCh, 10*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)))
		}()

		rx, tx, gen := newFakeEventRx(), newFakeTxConn(2), newFakeGeneralTx(false)
		netEvent(netCh, &Net{Rx: rx, Tx: tx, ReopenTx: noReopenTx, Gen: gen})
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

		// Metadata arriving before Announce 1, at 2 s, is in it.
		gnss := md.connect()
		if _, err := gnss.Write([]byte(testMetadataLine + "\n")); err != nil {
			t.Fatal(err)
		}

		time.Sleep(3100 * time.Millisecond)
		synctest.Wait()
		netEvent(netCh, nil)
		if !tx.closed || !gen.isClosed() {
			t.Errorf("transports not closed after the network went down")
		}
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
		if got := summarize(t, gen.sent); !reflect.DeepEqual(got, expect) {
			t.Errorf("got  %+v\nwant %+v", got, expect)
		}
		var announce1 *ptpmsg.AnnounceMsg
		for _, b := range gen.sent {
			var m ptpmsg.AnnounceMsg
			if m.UnmarshalBinary(b) == nil && m.MessageType() == ptpmsg.MessageTypeAnnounce && m.SequenceID == 1 {
				announce1 = &m
			}
		}
		if announce1 == nil || announce1.GrandmasterClockQuality != testMetadata.ClockQuality {
			t.Errorf("Announce 1 is %+v, want clockQuality %+v", announce1, testMetadata.ClockQuality)
		}

		// While the network is down, nothing is sent.
		time.Sleep(5 * time.Second)
		synctest.Wait()

		// When it comes up again, the sequence numbers continue.
		tx2, gen2 := newFakeTxConn(0), newFakeGeneralTx(false)
		netEvent(netCh, &Net{Rx: newFakeEventRx(), Tx: tx2, ReopenTx: noReopenTx, Gen: gen2})
		time.Sleep(1100 * time.Millisecond)
		synctest.Wait()
		cancel()
		<-done
		if !tx2.closed || !gen2.isClosed() {
			t.Errorf("transports not closed on shutdown")
		}
		select {
		case <-md.closed:
		default:
			t.Errorf("timing metadata listener not closed on shutdown")
		}
		expect2 := []sentMsg{
			{ptpmsg.MessageTypeFollowUp, 3, testEpochTime.Add(time.Second + 250)},
			{ptpmsg.MessageTypeAnnounce, 2, 0},
		}
		if got := summarize(t, gen2.sent); !reflect.DeepEqual(got, expect2) {
			t.Errorf("after the network came up again:\ngot  %+v\nwant %+v", got, expect2)
		}
	})
}

// TestInstanceWorkerBackpressure stalls the general socket while Delay_Reqs
// keep arriving: none of their Delay_Resps is dropped, Follow_Up and
// Announce still find room in the queue, and a Sync is skipped while the
// previous Sync's Follow_Up has not been written, the next Sync taking its
// sequenceId.
func TestInstanceWorkerBackpressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inst := ptp.NewInstance(ptp.Config{
			ClockIdentity:       testClockID,
			DomainNumber:        2,
			PTPMinorVersion:     1,
			LogAnnounceInterval: 1,
		})
		netCh := make(chan NetEvent)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			InstanceWorker(ctx, inst, newFakeListener(), netCh, 10*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)))
		}()
		const numReqs = 80
		rx := &fakeEventRx{ch: make(chan fakeRxPacket, numReqs), closed: make(chan struct{})}
		tx, gen := newFakeTxConn(0), newFakeGeneralTx(false)
		gen.gate = make(chan struct{})
		// Announce 0 is due at once, and its write stalls.
		netEvent(netCh, &Net{Rx: rx, Tx: tx, ReopenTx: noReopenTx, Gen: gen})
		var req ptpmsg.DelayReqMsg
		req.Init(ptpmsg.MessageTypeDelayReq, 1, ptpmsg.DelayReqLength)
		req.DomainNumber = 2
		req.SourcePortIdentity = testClientID
		for i := range numReqs {
			req.SequenceID = uint16(i)
			data, _ := req.MarshalBinary()
			rx.ch <- fakeRxPacket{data, testEpochTime + ptime.Time(i)}
		}
		// Sync 0 at 1 s gets a Follow_Up; Sync 1 at 2 s is skipped, since
		// that Follow_Up has not been written; Announce 1 at 2 s.
		time.Sleep(2100 * time.Millisecond)
		synctest.Wait()
		close(gen.gate)
		// Writing the queue wakes the loop to take the remaining Delay_Reqs,
		// before anything else is due.
		synctest.Wait()
		gen.mu.Lock()
		if n := len(gen.sent); n != numReqs+3 {
			t.Errorf("%d messages sent once the socket was unblocked, want %d", n, numReqs+3)
		}
		gen.mu.Unlock()
		// Sync 1 at 3 s.
		time.Sleep(time.Second)
		synctest.Wait()
		cancel()
		<-done
		expect := []sentMsg{
			{ptpmsg.MessageTypeFollowUp, 0, testEpochTime.Add(time.Second)},
			{ptpmsg.MessageTypeFollowUp, 1, testEpochTime.Add(2 * time.Second)},
		}
		for i := range numReqs {
			expect = append(expect, sentMsg{ptpmsg.MessageTypeDelayResp, uint16(i), testEpochTime + ptime.Time(i)})
		}
		expect = append(expect, sentMsg{ptpmsg.MessageTypeAnnounce, 0, 0}, sentMsg{ptpmsg.MessageTypeAnnounce, 1, 0})
		if got := summarize(t, gen.sent); !reflect.DeepEqual(got, expect) {
			t.Errorf("got  %+v\nwant %+v", got, expect)
		}
	})
}
