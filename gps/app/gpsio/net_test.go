package gpsio

import (
	"context"
	"io"
	"net"
	"testing"
)

func TestOpenTCPReadOnly(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	payload := []byte("$GNRMC,120000.00,A*00\r\n")
	go func() {
		srv, err := ln.Accept()
		if err != nil {
			return
		}
		defer srv.Close()
		_, _ = srv.Write(payload)
	}()
	c, err := OpenTCP(context.Background(), ln.Addr().String(), true)
	if err != nil {
		t.Fatalf("OpenTCP: %v", err)
	}
	defer c.Close()
	if !c.ReadOnly() {
		t.Error("expected ReadOnly() == true")
	}
	if _, err := c.Write([]byte("x")); err == nil {
		t.Error("expected Write to fail on read-only NetConn")
	}
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != string(payload) {
		t.Errorf("got %q, want %q", got, payload)
	}
}
