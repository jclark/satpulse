//go:build linux

package ptpgm

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

// TestListenMetadata uses real Unix sockets, which cannot run in a synctest
// bubble; nothing in it waits.
func TestListenMetadata(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "md")
	ln, err := ListenMetadata(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ListenMetadata(path); err == nil {
		t.Error("listening while another listener is open: no error")
	}
	// A socket left behind by a listener that has gone is stale.
	ln.SetUnlinkOnClose(false)
	ln.Close()
	ln, err = ListenMetadata(path)
	if err != nil {
		t.Fatalf("stale socket: %v", err)
	}
	ln.Close()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ListenMetadata(file); err == nil {
		t.Error("listening on a regular file: no error")
	}
	if _, err := net.Dial("unix", path); err == nil {
		t.Error("listener still accepting after Close")
	}
}
