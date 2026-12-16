// Package txts sends datagrams and reports their hardware TX timestamps.
//
// On Linux, a TX timestamp is not the result of a send: sendto returns once
// the datagram is queued, and its timestamp arrives later on the socket's
// error queue, identified by a key that SOF_TIMESTAMPING_OPT_ID gave the
// datagram. A Sender turns that into events tagged with the caller's own
// identifiers.
//
// From Linux 6.13, the sender sets each datagram's key with SCM_TS_OPT_ID,
// so matching a timestamp to its datagram is exact. Before that, the key
// comes from a per-socket counter and has to be predicted, and a failed send
// or a missing timestamp can leave predictions and late timestamps out of
// step. So without explicit keys a Sender accepts a timestamp only for the
// key it predicted, and after a failed send or a timeout it reopens the
// connection: the new socket's counter starts again, and late timestamps
// are discarded with the old socket.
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
	// Send sends b with key, and returns the key its timestamp will carry:
	// key itself, or the socket counter's next key if ExplicitKeys is false.
	Send(b []byte, key uint32) (uint32, error)
	ExplicitKeys() bool
	TimestampAvailable(timeout time.Duration) bool
	ReadTimestamp() (ts ptime.Time, key uint32, ok bool, err error)
	Close() error
}

// Event reports the TX timestamp of the datagram sent as ID, or Err if it
// could not be sent, has no hardware timestamp, or its timestamp did not
// arrive within the timeout. NotSent is set if it could not be sent.
type Event struct {
	ID      uint16
	TS      ptime.Time
	Err     error
	NotSent bool
}

var (
	// ErrTimeout is the Err of an Event for a datagram whose TX timestamp
	// did not arrive within the timeout.
	ErrTimeout = errors.New("TX timestamp did not arrive in time")

	// ErrReopened is the Err of an Event for a datagram still awaiting its
	// TX timestamp when the connection was reopened.
	ErrReopened = errors.New("connection reopened before TX timestamp arrived")

	// ErrNoConn is the Err of an Event for a datagram that was not sent
	// because there was no connection and it could not be reopened.
	ErrNoConn = errors.New("no connection to send on")
)

// Sender sends datagrams on a Conn and reports their TX timestamps.
type Sender struct {
	conn    Conn
	reopen  func() (Conn, error)
	timeout time.Duration
	lg      *slog.Logger
	reqs    chan sendRequest
}

type sendRequest struct {
	id uint16
	b  []byte
}

// NewSender returns a Sender that sends on conn and waits up to timeout for
// each datagram's TX timestamp. Without explicit keys, it replaces conn with
// a Conn from reopen after a failed send or a timeout. Neither conn nor
// reopen may be nil, since whether conn has explicit keys is only known once
// it has sent.
func NewSender(conn Conn, reopen func() (Conn, error), timeout time.Duration, lg *slog.Logger) *Sender {
	if conn == nil {
		panic("txts.NewSender: nil conn")
	}
	if reopen == nil {
		panic("txts.NewSender: nil reopen")
	}
	return &Sender{
		conn:    conn,
		reopen:  reopen,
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
// before checking its context, and so how long stopping a reader takes.
const readerPollTimeout = 100 * time.Millisecond

// rawTimestamp is an entry read from the error queue.
type rawTimestamp struct {
	key uint32
	ts  ptime.Time
	err error
}

// owner matches timestamps to the datagrams sent, and owns the Conn. It is
// used only by the goroutine running Run.
type owner struct {
	s           *Sender
	conn        Conn    // nil if reopening failed
	rd          *reader // reads conn's error queue
	nextKey     uint32
	pending     []pendingSend // in the order sent, so deadlines increase
	events      []Event       // events to report
	loggedNoExp bool
	reopenFails bool // whether a failure to reopen has been logged since the last success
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
	o := &owner{s: s, conn: s.conn}
	o.rd = startReader(ctx, o.conn, s.lg)
	defer o.closeConn()
	timer := time.NewTimer(0)
	timer.Stop()
	for {
		var raw <-chan rawTimestamp
		if o.rd != nil {
			raw = o.rd.raw
		}
		select {
		case <-ctx.Done():
			return
		case req := <-s.reqs:
			o.send(ctx, req)
		case r := <-raw:
			o.timestamp(r)
		case <-timer.C:
			if o.expire(time.Now()) && o.conn != nil && !o.conn.ExplicitKeys() {
				o.reopenConn(ctx)
			}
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

func (o *owner) send(ctx context.Context, req sendRequest) {
	if o.conn == nil {
		o.reopenConn(ctx)
		if o.conn == nil {
			o.events = append(o.events, Event{ID: req.id, Err: ErrNoConn, NotSent: true})
			return
		}
	}
	key, err := o.conn.Send(req.b, o.nextKey)
	o.nextKey++
	explicit := o.conn.ExplicitKeys()
	if !explicit && !o.loggedNoExp {
		o.s.lg.Info("kernel does not support SCM_TS_OPT_ID; predicting TX timestamp keys")
		o.loggedNoExp = true
	}
	if err != nil {
		o.events = append(o.events, Event{ID: req.id, Err: err, NotSent: true})
		if !explicit {
			o.reopenConn(ctx)
		}
		return
	}
	o.pending = append(o.pending, pendingSend{id: req.id, key: key, deadline: time.Now().Add(o.s.timeout)})
}

// timestamp reports the datagram whose key r has. A timestamp whose key is
// not pending, such as a late one for a datagram that has timed out, is
// dropped.
func (o *owner) timestamp(r rawTimestamp) {
	for i, p := range o.pending {
		if p.key == r.key {
			o.events = append(o.events, Event{ID: p.id, TS: r.ts, Err: r.err})
			o.pending = append(o.pending[:i], o.pending[i+1:]...)
			return
		}
	}
}

// expire reports the datagrams whose deadline has passed as timed out, and
// reports whether there were any.
func (o *owner) expire(now time.Time) bool {
	n := 0
	for n < len(o.pending) && !o.pending[n].deadline.After(now) {
		o.events = append(o.events, Event{ID: o.pending[n].id, Err: ErrTimeout})
		n++
	}
	o.pending = o.pending[n:]
	return n > 0
}

// reopenConn replaces the Conn with a new one from reopen, reporting any
// datagrams still pending as failed.
func (o *owner) reopenConn(ctx context.Context) {
	o.closeConn()
	for _, p := range o.pending {
		o.events = append(o.events, Event{ID: p.id, Err: ErrReopened})
	}
	o.pending = o.pending[:0]
	if ctx.Err() != nil {
		return
	}
	conn, err := o.s.reopen()
	if err != nil {
		if o.reopenFails {
			o.s.lg.Debug("cannot reopen the socket for TX timestamps", "err", err)
		} else {
			o.s.lg.Warn("cannot reopen the socket for TX timestamps", "err", err)
			o.reopenFails = true
		}
		return
	}
	if o.reopenFails {
		o.s.lg.Info("reopened the socket for TX timestamps")
		o.reopenFails = false
	}
	o.conn = conn
	o.rd = startReader(ctx, conn, o.s.lg)
}

// closeConn stops the reader and then closes the Conn, so that the Conn is
// never closed while the reader is using it.
func (o *owner) closeConn() {
	if o.rd != nil {
		o.rd.stop()
		o.rd = nil
	}
	if o.conn != nil {
		_ = o.conn.Close()
		o.conn = nil
	}
}

// reader passes each entry of a Conn's error queue to the owner.
type reader struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
	raw    chan rawTimestamp
}

func startReader(ctx context.Context, conn Conn, lg *slog.Logger) *reader {
	ctx, cancel := context.WithCancel(ctx)
	rd := &reader{cancel: cancel, raw: make(chan rawTimestamp)}
	rd.wg.Go(func() { rd.run(ctx, conn, lg) })
	return rd
}

// stop stops the reader and waits for it, which takes at most
// readerPollTimeout.
func (rd *reader) stop() {
	rd.cancel()
	rd.wg.Wait()
}

func (rd *reader) run(ctx context.Context, conn Conn, lg *slog.Logger) {
	failing := false
	for ctx.Err() == nil {
		if !conn.TimestampAvailable(readerPollTimeout) {
			continue
		}
		for {
			ts, key, ok, err := conn.ReadTimestamp()
			if !ok {
				if err != nil {
					if !failing {
						lg.Warn("error reading TX timestamps", "err", err)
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
			case rd.raw <- rawTimestamp{key: key, ts: ts, err: err}:
			case <-ctx.Done():
				return
			}
		}
	}
}
