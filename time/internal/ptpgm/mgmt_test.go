package ptpgm

import (
	"context"
	"io"
	"log/slog"
	"reflect"
	"testing"
	"testing/synctest"
)

func TestMgmtServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := newFakeMgmtConn()
		reqs := make(chan mgmtRequest)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runMgmtServer(ctx, conn, reqs, slog.New(slog.NewTextHandler(io.Discard, nil)))
		}()
		tests := []struct {
			name   string
			req    []byte
			reply  []byte
			expect []byte // written to conn; nil for nothing
		}{
			{name: "reply", req: []byte("get"), reply: []byte("response"), expect: []byte("response")},
			{name: "no reply", req: []byte("response"), reply: nil, expect: nil},
		}
		for _, tc := range tests {
			conn.in <- tc.req
			req := <-reqs
			if !reflect.DeepEqual(req.data, tc.req) {
				t.Errorf("%s: request %q, want %q", tc.name, req.data, tc.req)
			}
			req.reply <- tc.reply
			synctest.Wait()
			var got []byte
			if len(conn.out) > 0 {
				got = <-conn.out
			}
			if !reflect.DeepEqual(got, tc.expect) {
				t.Errorf("%s: wrote %q, want %q", tc.name, got, tc.expect)
			}
		}
		// Shutdown while waiting for the reply to a request.
		conn.in <- []byte("get")
		<-reqs
		cancel()
		<-done
		select {
		case <-conn.closed:
		default:
			t.Errorf("management socket not closed on shutdown")
		}
	})
}
