package ptpgm

import (
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"time"

	"github.com/jclark/satpulse/time/lib/ptp"
	"github.com/jclark/satpulse/time/lib/ptpmsg"
)

const (
	// metadataRetryInterval is how long to wait before trying again to
	// connect to the PTP server, after it could not be connected to or
	// closed the connection, so that either process can start first and a
	// server that keeps closing the connection is not reconnected to in a
	// loop.
	metadataRetryInterval = 5 * time.Second
	// metadataTimeout bounds connecting to the PTP server and writing to it,
	// so that a server that is not reading cannot block the goroutine.
	metadataTimeout = time.Second
)

// ServerSetter is a Setter that sends the grandmaster settings, as
// ptp.TimingMetadata, to a PTP server as lines of JSON over a Unix stream
// socket on which the server listens.
type ServerSetter struct {
	mailbox chan ptp.TimingMetadata
	done    chan struct{}
}

// NewServerSetter creates a ServerSetter for the server listening at path
// and starts its goroutine.
func NewServerSetter(path string, lg *slog.Logger) *ServerSetter {
	d := net.Dialer{Timeout: metadataTimeout}
	return newServerSetter(func() (net.Conn, error) { return d.Dial("unix", path) }, lg.With("path", path))
}

func newServerSetter(dial func() (net.Conn, error), lg *slog.Logger) *ServerSetter {
	s := &ServerSetter{mailbox: make(chan ptp.TimingMetadata, 1), done: make(chan struct{})}
	go func() {
		runMetadataSender(dial, s.mailbox, lg)
		close(s.done)
	}()
	return s
}

// Set implements Setter. The timing metadata in gs replaces any that the
// goroutine has not yet taken; the UTC offset and leap flags are not sent.
func (s *ServerSetter) Set(gs ptpmsg.GrandmasterSettings) {
	putLatest(s.mailbox, ptp.TimingMetadata{
		ClockQuality:       gs.ClockQuality,
		TimeTraceable:      gs.TimeFlags&ptpmsg.TimeTraceable != 0,
		FrequencyTraceable: gs.TimeFlags&ptpmsg.FrequencyTraceable != 0,
		TimeSource:         gs.TimeSource,
	})
}

// Close implements Setter. It sends the last timing metadata if connected,
// and then closes the connection, which tells the server that the time
// source has gone.
func (s *ServerSetter) Close() {
	close(s.mailbox)
	<-s.done
}

// metadataSender keeps the latest timing metadata and sends it to the PTP
// server on connecting and whenever it changes.
type metadataSender struct {
	dial   func() (net.Conn, error)
	lg     *slog.Logger
	md     *ptp.TimingMetadata // nil until the first metadata
	conn   net.Conn            // nil while not connected
	closed chan struct{}       // closed by conn's reader when the server closes conn
	retry  <-chan time.Time    // non-nil while a connection attempt is due
	failed bool                // whether the last connection attempt failed and was logged
}

func runMetadataSender(dial func() (net.Conn, error), mailbox <-chan ptp.TimingMetadata, lg *slog.Logger) {
	lg.Debug("the PTP timing metadata goroutine has started")
	s := &metadataSender{dial: dial, lg: lg}
	defer s.disconnect()
	for {
		select {
		case md, ok := <-mailbox:
			if !ok {
				lg.Debug("the PTP timing metadata goroutine is about to exit")
				return
			}
			s.update(md)
		case <-s.closed:
			lg.Info("the PTP server closed the timing metadata connection")
			s.disconnect()
			s.retry = time.After(metadataRetryInterval)
		case <-s.retry:
			s.connect()
		}
	}
}

func (s *metadataSender) update(md ptp.TimingMetadata) {
	if s.md != nil && *s.md == md {
		return
	}
	s.md = &md
	if s.conn != nil {
		s.send()
	} else if s.retry == nil {
		s.connect()
	}
}

func (s *metadataSender) connect() {
	s.retry = nil
	conn, err := s.dial()
	if err != nil {
		if !s.failed {
			s.lg.Info("cannot connect to the PTP server's timing metadata socket", "err", err)
			s.failed = true
		}
		s.retry = time.After(metadataRetryInterval)
		return
	}
	s.lg.Info("connected to the PTP server's timing metadata socket")
	s.failed = false
	s.conn = conn
	closed := make(chan struct{})
	s.closed = closed
	go func() {
		// The server sends nothing yet, so all a read can tell is that the
		// server has closed the connection.
		io.Copy(io.Discard, conn)
		close(closed)
	}()
	s.send()
}

func (s *metadataSender) send() {
	b, err := json.Marshal(s.md)
	if err != nil {
		panic(err)
	}
	s.conn.SetWriteDeadline(time.Now().Add(metadataTimeout))
	if _, err := s.conn.Write(append(b, '\n')); err != nil {
		s.lg.Warn("error writing to the PTP server's timing metadata socket", "err", err)
		s.disconnect()
		s.retry = time.After(metadataRetryInterval)
		return
	}
	cq := s.md.ClockQuality
	s.lg.Info("sent timing metadata to the PTP server", "clockClass", cq.ClockClass, "clockAccuracy", cq.ClockAccuracy,
		"offsetScaledLogVariance", cq.OffsetScaledLogVariance, "timeTraceable", s.md.TimeTraceable)
}

// disconnect closes the connection, if any, and waits for its reader to stop.
func (s *metadataSender) disconnect() {
	if s.conn == nil {
		return
	}
	s.conn.Close()
	<-s.closed
	s.conn = nil
	s.closed = nil
}
