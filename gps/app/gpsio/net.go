package gpsio

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/jclark/satpulse/gps/gpsprot"
)

type NetConn struct {
	conn     net.Conn
	readOnly bool
	mu       sync.Mutex
	closed   bool
	closeErr error
}

var _ Conn = (*NetConn)(nil)

func OpenSocket(path string) (*NetConn, error) {
	conn, err := net.Dial("unix", path)
	if err != nil {
		return nil, err
	}
	return &NetConn{conn: conn}, nil
}

// OpenTCP dials a TCP address and returns a NetConn.
// When readOnly is true, writes are rejected and ReadOnly reports true.
func OpenTCP(ctx context.Context, addr string, readOnly bool) (*NetConn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	return &NetConn{conn: conn, readOnly: readOnly}, nil
}

func (c *NetConn) LocalAddr() string {
	return c.conn.LocalAddr().String()
}

func (c *NetConn) Read(p []byte) (int, error) {
	deadline := time.Now().Add(readTimeout)
	c.conn.SetReadDeadline(deadline)
	n, err := c.conn.Read(p)
	if err != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		// scanner assumes we get io.EOF on end of stream
		if c.closed {
			err = io.EOF
		}
	}
	return n, err
}

func (c *NetConn) Write(p []byte) (int, error) {
	if c.readOnly {
		return 0, errors.New("connection is read-only")
	}
	return c.conn.Write(p)
}

// WritePacket writes bytes to the socket without output packet logging.
func (c *NetConn) WritePacket(p []byte, _ gpsprot.PacketFormat) (int, error) {
	return c.Write(p)
}

// Speed returns 0 because a socket has no host serial port speed.
func (c *NetConn) Speed() int { return 0 }

// SetPacketLog completes the log's output half immediately because socket
// connections do not support output packet logging.
func (c *NetConn) SetPacketLog(pl *PacketLog) {
	pl.SemiClose()
}

func (c *NetConn) Buffered() (int, error) {
	return 0, nil
}

func (c *NetConn) ReadOnly() bool {
	return c.readOnly
}

// Direct reports that a unix-socket port is not a direct hardware
// attachment: there is a process at the far end, so callers cannot
// assume prompt input.
func (c *NetConn) Direct() bool {
	return false
}

func (c *NetConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		err := c.closeErr
		c.closeErr = nil
		return err
	}
	c.closed = true
	return c.conn.Close()
}

// Drain is a no-op on a socket: there is no serial output buffer to flush,
// and the daemon (which alone uses socket connections) never calls it.
func (c *NetConn) Drain() error { return nil }

func (c *NetConn) SetDetected() {}

func (c *NetConn) Stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	c.closeErr = c.conn.Close()
}
