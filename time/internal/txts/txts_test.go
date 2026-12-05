package txts

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
)

// fakeConn gives datagrams keys as the kernel does: the key passed to Send
// if explicit, otherwise the socket's counter, which a failed send may use
// up when bumpOnFail is set.
type fakeConn struct {
	mu         sync.Mutex
	explicit   bool
	counter    uint32
	failNext   bool
	bumpOnFail bool
	autoStamp  ptime.Time // if non-zero, Send queues the datagram's timestamp at once
	keys       []uint32   // key of each datagram sent
	queue      chan rawTimestamp
	ready      []rawTimestamp
	closed     bool
	usedClosed bool
}

func newFakeConn(explicit bool) *fakeConn {
	return &fakeConn{explicit: explicit, queue: make(chan rawTimestamp, 8)}
}

func (f *fakeConn) Send(b []byte, key uint32) (uint32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usedClosed = f.usedClosed || f.closed
	if f.failNext {
		f.failNext = false
		if f.bumpOnFail && !f.explicit {
			f.counter++
		}
		return 0, errSend
	}
	if !f.explicit {
		key = f.counter
		f.counter++
	}
	f.keys = append(f.keys, key)
	if f.autoStamp != 0 {
		f.queue <- rawTimestamp{key: key, ts: f.autoStamp}
		f.autoStamp = 0
	}
	return key, nil
}

func (f *fakeConn) ExplicitKeys() bool {
	return f.explicit
}

func (f *fakeConn) TimestampAvailable(timeout time.Duration) bool {
	f.mu.Lock()
	f.usedClosed = f.usedClosed || f.closed
	f.mu.Unlock()
	select {
	case r := <-f.queue:
		f.mu.Lock()
		f.ready = append(f.ready, r)
		f.mu.Unlock()
		return true
	case <-time.After(timeout):
		return false
	}
}

func (f *fakeConn) ReadTimestamp() (ptime.Time, uint32, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.ready) == 0 {
		return 0, 0, false, nil
	}
	r := f.ready[0]
	f.ready = f.ready[1:]
	return r.ts, r.key, true, r.err
}

func (f *fakeConn) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

// stamp queues the TX timestamp of the nth datagram sent successfully.
func (f *fakeConn) stamp(n int, ts ptime.Time, err error) {
	f.mu.Lock()
	key := f.keys[n]
	f.mu.Unlock()
	f.queue <- rawTimestamp{key: key, ts: ts, err: err}
}

func (f *fakeConn) set(fn func(f *fakeConn)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

var (
	errSend = errors.New("sendmsg failed")
	errNoHW = errors.New("no hardware timestamp")
)

type senderStep struct {
	name   string
	step   func()
	expect []Event
}

// runSender runs steps against a Sender with a timeout of 10 ms, whose
// connections come from conns: the first is the initial one, the rest are
// returned by reopen. Each step's events are those reported once
// everything is idle; a step that makes the Sender reopen its connection
// must sleep for readerPollTimeout, the longest it takes the old reader to
// stop. When the steps are done, it stops the Sender and
// checks that every connection used was closed, and not used after that.
func runSender(t *testing.T, conns []*fakeConn, steps func(s *Sender) []senderStep) {
	opened := 1
	reopen := func() (Conn, error) {
		if opened == len(conns) {
			return nil, errors.New("no more connections")
		}
		opened++
		return conns[opened-1], nil
	}
	s := NewSender(conns[0], reopen, 10*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)))
	events := make(chan Event, 8)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Run(ctx, events)
	}()
	for _, tc := range steps(s) {
		tc.step()
		synctest.Wait()
		var got []Event
		for len(events) > 0 {
			got = append(got, <-events)
		}
		if !reflect.DeepEqual(got, tc.expect) {
			t.Errorf("%s:\ngot  %+v\nwant %+v", tc.name, got, tc.expect)
		}
	}
	cancel()
	<-done
	for i, c := range conns[:opened] {
		c.mu.Lock()
		if !c.closed {
			t.Errorf("connection %d not closed", i)
		}
		if c.usedClosed {
			t.Errorf("connection %d used after it was closed", i)
		}
		c.mu.Unlock()
	}
}

func send(t *testing.T, s *Sender, id uint16) {
	if !s.Send(id, []byte{byte(id)}) {
		t.Fatalf("Send(%d) reported a full queue", id)
	}
	synctest.Wait()
}

func TestSenderExplicitKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := newFakeConn(true)
		runSender(t, []*fakeConn{conn}, func(s *Sender) []senderStep {
			return []senderStep{
				{
					name:   "timestamp",
					step:   func() { send(t, s, 10); conn.stamp(0, 1000, nil) },
					expect: []Event{{ID: 10, TS: 1000}},
				},
				{
					name: "timestamp straight after the send",
					step: func() {
						conn.set(func(f *fakeConn) { f.autoStamp = 2000 })
						send(t, s, 11)
					},
					expect: []Event{{ID: 11, TS: 2000}},
				},
				{
					name:   "timeout",
					step:   func() { send(t, s, 12); time.Sleep(20 * time.Millisecond) },
					expect: []Event{{ID: 12, Err: ErrTimeout}},
				},
				{
					name: "timestamp after the timeout",
					step: func() { conn.stamp(2, 3000, nil) },
				},
				{
					name:   "two outstanding, timestamps in reverse order",
					step:   func() { send(t, s, 13); send(t, s, 14); conn.stamp(4, 5000, nil); conn.stamp(3, 4000, nil) },
					expect: []Event{{ID: 14, TS: 5000}, {ID: 13, TS: 4000}},
				},
				{
					name:   "no hardware timestamp",
					step:   func() { send(t, s, 15); conn.stamp(5, 0, errNoHW) },
					expect: []Event{{ID: 15, Err: errNoHW}},
				},
				{
					name: "failed send",
					step: func() {
						conn.set(func(f *fakeConn) { f.failNext = true })
						send(t, s, 16)
					},
					expect: []Event{{ID: 16, Err: errSend, NotSent: true}},
				},
				{
					name:   "same connection after a failed send",
					step:   func() { send(t, s, 17); conn.stamp(6, 6000, nil) },
					expect: []Event{{ID: 17, TS: 6000}},
				},
			}
		})
	})
}

func TestSenderCounterKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conns := []*fakeConn{newFakeConn(false), newFakeConn(false), newFakeConn(false)}
		runSender(t, conns, func(s *Sender) []senderStep {
			return []senderStep{
				{
					name:   "timestamp",
					step:   func() { send(t, s, 10); conns[0].stamp(0, 1000, nil) },
					expect: []Event{{ID: 10, TS: 1000}},
				},
				{
					name:   "timeout reopens the connection",
					step:   func() { send(t, s, 11); time.Sleep(20*time.Millisecond + readerPollTimeout) },
					expect: []Event{{ID: 11, Err: ErrTimeout}},
				},
				{
					name:   "keys start again on the new connection",
					step:   func() { send(t, s, 12); conns[1].stamp(0, 2000, nil) },
					expect: []Event{{ID: 12, TS: 2000}},
				},
				{
					name: "failed send that uses up a key reopens the connection",
					step: func() {
						send(t, s, 13)
						conns[1].set(func(f *fakeConn) { f.failNext, f.bumpOnFail = true, true })
						send(t, s, 14)
						time.Sleep(readerPollTimeout)
					},
					expect: []Event{{ID: 14, Err: errSend, NotSent: true}, {ID: 13, Err: ErrReopened}},
				},
				{
					name:   "after the failed send",
					step:   func() { send(t, s, 15); conns[2].stamp(0, 3000, nil) },
					expect: []Event{{ID: 15, TS: 3000}},
				},
				{
					name:   "reopen fails",
					step:   func() { send(t, s, 16); time.Sleep(20*time.Millisecond + readerPollTimeout) },
					expect: []Event{{ID: 16, Err: ErrTimeout}},
				},
				{
					name:   "send with no connection",
					step:   func() { send(t, s, 17) },
					expect: []Event{{ID: 17, Err: ErrNoConn, NotSent: true}},
				},
			}
		})
	})
}

func TestSendQueueFull(t *testing.T) {
	reopen := func() (Conn, error) { return nil, errors.New("not reopened") }
	s := NewSender(newFakeConn(true), reopen, time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)))
	got := []bool{s.Send(1, nil), s.Send(2, nil)}
	if expect := []bool{true, false}; !reflect.DeepEqual(got, expect) {
		t.Errorf("got %v, want %v", got, expect)
	}
}
