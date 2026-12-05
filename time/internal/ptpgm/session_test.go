package ptpgm

import (
	"io"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"
)

// TestNetSession fills the general writer's queue while its socket is
// blocked, then stops the session, which must unblock the write.
func TestNetSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tx := newFakeTxConn(0)
		gen := newFakeGeneralTx(true)
		s := startNetSession(t.Context(), &Net{Rx: newFakeEventRx(), Tx: tx, ReopenTx: noReopenTx, Gen: gen}, 10*time.Millisecond,
			slog.New(slog.NewTextHandler(io.Discard, nil)))
		if !s.sendGeneral([]byte{0}) {
			t.Fatal("first message dropped")
		}
		// The writer has taken the first message and is blocked writing it.
		synctest.Wait()
		accepted := 0
		for range genQueueLen + 1 {
			if s.sendGeneral([]byte{1}) {
				accepted++
			}
		}
		if accepted != genQueueLen {
			t.Errorf("accepted %d messages while blocked, want %d", accepted, genQueueLen)
		}
		s.stop()
		done := make(chan struct{})
		go func() {
			s.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("session did not stop")
		}
		tx.mu.Lock()
		defer tx.mu.Unlock()
		if !tx.closed || !gen.isClosed() {
			t.Errorf("transports not closed when the session stopped")
		}
	})
}
