//go:build linux

package ptpgm

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"syscall"
)

// ListenMetadata listens for the GNSS end's timing metadata connection on
// the Unix stream socket at path. A socket already at path that refuses a
// connection is stale, and is removed first. If another process accepts the
// connection, or path is something other than a socket, it returns an
// error.
func ListenMetadata(path string) (*net.UnixListener, error) {
	fi, err := os.Lstat(path)
	if err == nil {
		if fi.Mode().Type() != fs.ModeSocket {
			return nil, fmt.Errorf("timing metadata socket %s exists and is not a socket", path)
		}
		conn, err := net.Dial("unix", path)
		if err == nil {
			conn.Close()
			return nil, fmt.Errorf("another PTP server is listening on timing metadata socket %s", path)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("checking timing metadata socket %s: %w", path, err)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("removing stale timing metadata socket %s: %w", path, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("timing metadata socket %s: %w", path, err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("listening on timing metadata socket %s: %w", path, err)
	}
	return ln, nil
}
