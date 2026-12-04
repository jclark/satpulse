package ptpgm

import (
	"bufio"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"reflect"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jclark/satpulse/time/lib/ptp"
	"github.com/jclark/satpulse/time/lib/ptpmsg"
)

// fakeMetadataServer stands in for a PTP server listening for timing
// metadata, accepting connections over net.Pipe.
type fakeMetadataServer struct {
	listening atomic.Bool
	accepted  chan net.Conn
}

func (fs *fakeMetadataServer) dial() (net.Conn, error) {
	if !fs.listening.Load() {
		return nil, syscall.ECONNREFUSED
	}
	c, sc := net.Pipe()
	fs.accepted <- sc
	return c, nil
}

func TestServerSetter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fs := &fakeMetadataServer{accepted: make(chan net.Conn, 1)}
		s := newServerSetter(fs.dial, slog.New(slog.DiscardHandler))
		expectNoConn := func() {
			t.Helper()
			synctest.Wait()
			select {
			case <-fs.accepted:
				t.Fatalf("unexpected connection")
			default:
			}
		}
		recv := func(r *bufio.Reader) ptp.TimingMetadata {
			t.Helper()
			line, err := r.ReadString('\n')
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var md ptp.TimingMetadata
			if err := json.Unmarshal([]byte(line), &md); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			return md
		}
		inSyncQuality := ptpmsg.ClockQuality{
			ClockClass:              ptpmsg.ClockClassSyncPrimaryRef,
			ClockAccuracy:           ptpmsg.ClockAccuracyWithin100ns,
			OffsetScaledLogVariance: 0x4E5D,
		}
		inSyncSettings := ptpmsg.GrandmasterSettings{
			ClockQuality: inSyncQuality,
			UTCOffset:    37,
			TimeFlags:    ptpmsg.CurrentUTCOffsetValid | ptpmsg.PTPTimescale | ptpmsg.TimeTraceable | ptpmsg.FrequencyTraceable,
			TimeSource:   ptpmsg.TimeSourceGNSS,
		}
		inSync := ptp.TimingMetadata{
			ClockQuality:       inSyncQuality,
			TimeTraceable:      true,
			FrequencyTraceable: true,
			TimeSource:         ptpmsg.TimeSourceGNSS,
		}
		noSync := ptp.TimingMetadata{
			ClockQuality: noSyncClockQuality,
			TimeSource:   ptpmsg.TimeSourceGNSS,
		}

		// Set while the server is not listening; connecting is retried later.
		s.Set(inSyncSettings)
		synctest.Wait()
		fs.listening.Store(true)
		expectNoConn()
		time.Sleep(metadataRetryInterval)
		sc := <-fs.accepted
		r := bufio.NewReader(sc)
		if got := recv(r); !reflect.DeepEqual(got, inSync) {
			t.Errorf("on connecting: got %+v\nwant %+v", got, inSync)
		}

		// A change in the leap second state alone sends nothing, so the next
		// line is the change of sync state.
		leapSettings := inSyncSettings
		leapSettings.TimeFlags |= ptpmsg.Leap61
		s.Set(leapSettings)
		synctest.Wait()
		s.Set(ptpmsg.GrandmasterSettings{
			ClockQuality: noSyncClockQuality,
			UTCOffset:    37,
			TimeFlags:    ptpmsg.CurrentUTCOffsetValid | ptpmsg.PTPTimescale | ptpmsg.Leap61,
			TimeSource:   ptpmsg.TimeSourceGNSS,
		})
		if got := recv(r); !reflect.DeepEqual(got, noSync) {
			t.Errorf("on change: got %+v\nwant %+v", got, noSync)
		}

		// The server closing the connection makes the setter reconnect and
		// resend after the retry interval.
		sc.Close()
		expectNoConn()
		time.Sleep(metadataRetryInterval)
		sc = <-fs.accepted
		r = bufio.NewReader(sc)
		if got := recv(r); !reflect.DeepEqual(got, noSync) {
			t.Errorf("on reconnecting: got %+v\nwant %+v", got, noSync)
		}

		// Closing the setter closes the connection.
		s.Close()
		if _, err := r.ReadByte(); err != io.EOF {
			t.Errorf("after close: got %v, want EOF", err)
		}
		expectNoConn()
	})
}
