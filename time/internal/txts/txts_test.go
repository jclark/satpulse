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

// fakeConn gives datagrams keys as the kernel does: a failed send uses up a
// kernel key when bumpOnFail is set, though Send does not count it.
type fakeConn struct {
	mu         sync.Mutex
	sendKey    uint32 // the key Send returns next
	failNext   bool
	bumpOnFail bool
	autoStamp  ptime.Time // if non-zero, Send queues the datagram's timestamp at once
	kernelKeys []uint32   // kernel key of each datagram sent
	kernelKey  uint32
	queue      chan rawTimestamp
	ready      []rawTimestamp
	closed     bool
	usedClosed bool
}

func newFakeConn() *fakeConn {
	return &fakeConn{queue: make(chan rawTimestamp, 8)}
}

func (f *fakeConn) Send(b []byte) (uint32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usedClosed = f.usedClosed || f.closed
	if f.failNext {
		f.failNext = false
		if f.bumpOnFail {
			f.kernelKey++
		}
		return 0, errors.New("sendto failed")
	}
	f.kernelKeys = append(f.kernelKeys, f.kernelKey)
	if f.autoStamp != 0 {
		f.queue <- rawTimestamp{key: f.kernelKey, ts: f.autoStamp}
		f.autoStamp = 0
	}
	f.kernelKey++
	key := f.sendKey
	f.sendKey++
	return key, nil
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
	key := f.kernelKeys[n]
	f.mu.Unlock()
	f.queue <- rawTimestamp{key: key, ts: ts, err: err}
}

var errNoHW = errors.New("no hardware timestamp")

// TestSender runs a sequence of steps against one Sender, with a timeout of
// 10 ms. Each step's events are those reported once everything is idle.
func TestSender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := newFakeConn()
		s := NewSender(conn, 10*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)))
		events := make(chan Event, 8)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.Run(ctx, events)
		}()
		send := func(id uint16) {
			if !s.Send(id, []byte{byte(id)}) {
				t.Fatalf("Send(%d) reported a full queue", id)
			}
		}
		sendErr := errors.New("sendto failed")
		tests := []struct {
			name   string
			step   func()
			expect []Event
		}{
			{
				name:   "timestamp",
				step:   func() { send(10); synctest.Wait(); conn.stamp(0, 1000, nil) },
				expect: []Event{{ID: 10, TS: 1000}},
			},
			{
				name: "timestamp straight after the send",
				step: func() {
					conn.mu.Lock()
					conn.autoStamp = 2000
					conn.mu.Unlock()
					send(11)
				},
				expect: []Event{{ID: 11, TS: 2000}},
			},
			{
				name:   "timeout",
				step:   func() { send(12); time.Sleep(20 * time.Millisecond) },
				expect: []Event{{ID: 12, Err: ErrTimeout}},
			},
			{
				name: "timestamp after the timeout",
				step: func() { conn.stamp(2, 3000, nil) },
			},
			{
				name:   "no hardware timestamp",
				step:   func() { send(13); synctest.Wait(); conn.stamp(3, 0, errNoHW) },
				expect: []Event{{ID: 13, Err: errNoHW}},
			},
			{
				name: "failed send that uses up a kernel key",
				step: func() {
					conn.mu.Lock()
					conn.failNext, conn.bumpOnFail = true, true
					conn.mu.Unlock()
					send(14)
				},
				expect: []Event{{ID: 14, Err: sendErr}},
			},
			{
				name:   "timestamp after the key offset",
				step:   func() { send(15); synctest.Wait(); conn.stamp(4, 4000, nil) },
				expect: []Event{{ID: 15, TS: 4000}},
			},
			{
				name:   "keys stay resynchronized",
				step:   func() { send(16); synctest.Wait(); conn.stamp(5, 5000, nil) },
				expect: []Event{{ID: 16, TS: 5000}},
			},
		}
		for _, tc := range tests {
			tc.step()
			synctest.Wait()
			var got []Event
			for len(events) > 0 {
				got = append(got, <-events)
			}
			for i := range got {
				if got[i].Err != nil && got[i].Err.Error() == sendErr.Error() {
					got[i].Err = sendErr
				}
			}
			if !reflect.DeepEqual(got, tc.expect) {
				t.Errorf("%s:\ngot  %+v\nwant %+v", tc.name, got, tc.expect)
			}
		}
		cancel()
		<-done
		conn.mu.Lock()
		defer conn.mu.Unlock()
		if !conn.closed {
			t.Errorf("Conn not closed when Run returned")
		}
		if conn.usedClosed {
			t.Errorf("Conn used after it was closed")
		}
	})
}

func TestSendQueueFull(t *testing.T) {
	s := NewSender(newFakeConn(), time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)))
	got := []bool{s.Send(1, nil), s.Send(2, nil)}
	if expect := []bool{true, false}; !reflect.DeepEqual(got, expect) {
		t.Errorf("got %v, want %v", got, expect)
	}
}
