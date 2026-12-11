//go:build linux

package ifwait

import (
	"errors"
	"testing"
)

// TestSetCondAfterFailure checks that once watching has stopped with an
// error, SetCond keeps the error and returns a closed channel, rather than
// one that is never sent to.
func TestSetCondAfterFailure(t *testing.T) {
	w := &IfWaiter{ifname: "test"}
	ch := w.SetCond(nil)
	errFail := errors.New("receive failed")
	w.fail(errFail)
	if _, ok := <-ch; ok {
		t.Error("pending channel received flags, want closed")
	}
	if _, ok := <-w.SetCond(nil); ok {
		t.Error("channel from SetCond after failure received flags, want closed")
	}
	if err := w.Err(); err != errFail {
		t.Errorf("Err() = %v, want %v", err, errFail)
	}
}
