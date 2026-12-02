// Package txts sends datagrams and reports their hardware TX timestamps.
//
// On Linux, a TX timestamp is not the result of a send: sendto returns once
// the datagram is queued, and its timestamp arrives later on the socket's
// error queue, identified by a key that SOF_TIMESTAMPING_OPT_ID gave the
// datagram. A Sender turns that into events tagged with the caller's own
// identifiers.
package txts

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
)

// Conn is the part of sockts.TxConn that a Sender uses.
type Conn interface {
	Send(b []byte) (key uint32, err error)
	TimestampAvailable(timeout time.Duration) bool
	ReadTimestamp() (ts ptime.Time, key uint32, ok bool, err error)
	Close() error
}

// Event reports the TX timestamp of the datagram sent as ID, or Err if it
// could not be sent, has no hardware timestamp, or its timestamp did not
// arrive within the timeout.
type Event struct {
	ID  uint16
	TS  ptime.Time
	Err error
}

// ErrTimeout is the Err of an Event for a datagram whose TX timestamp did
// not arrive within the timeout.
var ErrTimeout = errors.New("TX timestamp did not arrive in time")

// Sender sends datagrams on a Conn and reports their TX timestamps.
type Sender struct {
	conn    Conn
	timeout time.Duration
	lg      *slog.Logger
	reqs    chan sendRequest
}

type sendRequest struct {
	id uint16
	b  []byte
}

// NewSender returns a Sender that sends on conn and waits up to timeout for
// each datagram's TX timestamp.
func NewSender(conn Conn, timeout time.Duration, lg *slog.Logger) *Sender {
	return &Sender{
		conn:    conn,
		timeout: timeout,
		lg:      lg,
		reqs:    make(chan sendRequest, 1),
	}
}

// Send queues b to be sent as id, without blocking. It reports false if the
// queue is full, in which case b is not sent.
func (s *Sender) Send(id uint16, b []byte) bool {
	select {
	case s.reqs <- sendRequest{id: id, b: b}:
		return true
	default:
		return false
	}
}

// readerPollTimeout bounds how long the reader waits for the error queue
// before checking its context, and so how long stopping a Sender takes.
const readerPollTimeout = 100 * time.Millisecond

// rawTimestamp is an entry read from the error queue.
type rawTimestamp struct {
	key uint32
	ts  ptime.Time
	err error
}

// owner matches timestamps to the datagrams sent. It is used only by the
// goroutine running Run.
type owner struct {
	pending []pendingSend // in the order sent, so keys and deadlines increase
	offset  uint32        // added to the keys Send returns to get the kernel's
	events  []Event       // events to report
}

type pendingSend struct {
	id       uint16
	key      uint32
	deadline time.Time
}

// Run sends the datagrams given to Send and reports an Event for each on
// events, until ctx is canceled. It returns once its goroutines have
// stopped, after closing the Conn.
func (s *Sender) Run(ctx context.Context, events chan<- Event) {
	ctx, cancel := context.WithCancel(ctx)
	raw := make(chan rawTimestamp)
	var wg sync.WaitGroup
	wg.Go(func() { s.runReader(ctx, raw) })
	defer func() {
		cancel()
		wg.Wait()
		_ = s.conn.Close()
	}()
	var o owner
	timer := time.NewTimer(0)
	timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case req := <-s.reqs:
			key, err := s.conn.Send(req.b)
			if err != nil {
				o.events = append(o.events, Event{ID: req.id, Err: err})
			} else {
				o.sent(req.id, key, time.Now().Add(s.timeout))
			}
		case r := <-raw:
			o.timestamp(r)
		case <-timer.C:
			o.expire(time.Now())
		}
		for _, ev := range o.events {
			select {
			case events <- ev:
			case <-ctx.Done():
				return
			}
		}
		o.events = o.events[:0]
		if len(o.pending) == 0 {
			timer.Stop()
		} else {
			timer.Reset(time.Until(o.pending[0].deadline))
		}
	}
}

// runReader passes each entry of the error queue to the owner.
func (s *Sender) runReader(ctx context.Context, out chan<- rawTimestamp) {
	failing := false
	for ctx.Err() == nil {
		if !s.conn.TimestampAvailable(readerPollTimeout) {
			continue
		}
		for {
			ts, key, ok, err := s.conn.ReadTimestamp()
			if !ok {
				if err != nil {
					if !failing {
						s.lg.Warn("error reading TX timestamps", "err", err)
					}
					failing = true
					// The error queue stays readable, so wait before
					// trying again rather than spin.
					select {
					case <-time.After(readerPollTimeout):
					case <-ctx.Done():
						return
					}
				}
				break
			}
			failing = false
			select {
			case out <- rawTimestamp{key: key, ts: ts, err: err}:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (o *owner) sent(id uint16, key uint32, deadline time.Time) {
	o.pending = append(o.pending, pendingSend{id: id, key: key + o.offset, deadline: deadline})
}

// timestamp reports the datagram whose key r has. A key older than any
// pending datagram's is for one that has timed out, and is dropped. A key
// newer than the oldest pending datagram's but not pending means that a
// failed send used up a key in the kernel: the keys are resynchronized and
// the timestamp is taken as the oldest pending datagram's.
func (o *owner) timestamp(r rawTimestamp) {
	if len(o.pending) == 0 || int32(r.key-o.pending[0].key) < 0 {
		return
	}
	i := 0
	for i < len(o.pending) && o.pending[i].key != r.key {
		i++
	}
	if i == len(o.pending) {
		delta := r.key - o.pending[0].key
		o.offset += delta
		for j := range o.pending {
			o.pending[j].key += delta
		}
		i = 0
	}
	o.events = append(o.events, Event{ID: o.pending[i].id, TS: r.ts, Err: r.err})
	o.pending = append(o.pending[:i], o.pending[i+1:]...)
}

// expire reports the datagrams whose deadline has passed as timed out.
func (o *owner) expire(now time.Time) {
	n := 0
	for n < len(o.pending) && !o.pending[n].deadline.After(now) {
		o.events = append(o.events, Event{ID: o.pending[n].id, Err: ErrTimeout})
		n++
	}
	o.pending = o.pending[n:]
}
