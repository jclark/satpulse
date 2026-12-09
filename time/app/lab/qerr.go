package lab

import (
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/jclark/satpulse/gps/gpsprot"
)

const (
	// taiMinusUTC is the fixed TAI-UTC offset used to convert TAI time-pulse
	// messages to system UTC seconds for matching against tPulse.
	taiMinusUTC = 37
	// maxQErrNs is the maximum acceptable |PulseOffset| in nanoseconds, matching satpulsed.
	maxQErrNs   = 100.0
	qErrBufSize = 8
)

type qErrEntry struct {
	sec  int64
	qErr float64
}

// qErrStore holds recent pre-pulse quantization error messages for one channel.
type qErrStore struct {
	mu      sync.Mutex
	entries []qErrEntry
}

func newQErrStore() *qErrStore {
	return &qErrStore{
		entries: make([]qErrEntry, 0, qErrBufSize),
	}
}

// add records a pre-pulse TimeMsg if it carries a valid PulseOffset and whole-second time.
func (s *qErrStore) add(chanName string, msg *gpsprot.TimeMsg, lg *slog.Logger, onWarning func(string)) bool {
	if msg.Ref != gpsprot.PrePulse || !msg.PulseOffset.IsSet() {
		return false
	}
	sec, ok := timeMsgUTCSecond(msg)
	if !ok {
		return false
	}
	q := msg.PulseOffset.Get()
	if math.IsNaN(q) || math.IsInf(q, 0) || math.Abs(q) > maxQErrNs {
		warn := fmt.Sprintf("channel %s: rejected pulse offset %.3f ns (limit %.0f ns)", chanName, q, maxQErrNs)
		lg.Warn(warn, "channel", chanName, "pulseOffset", q, "tag", msg.Tag, "msgID", msg.NativeMsgID)
		if onWarning != nil {
			onWarning(warn)
		}
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.entries {
		if s.entries[i].sec == sec {
			s.entries[i].qErr = q
			return true
		}
	}
	if len(s.entries) == qErrBufSize {
		copy(s.entries, s.entries[1:])
		s.entries = s.entries[:qErrBufSize-1]
	}
	s.entries = append(s.entries, qErrEntry{sec: sec, qErr: q})
	return true
}

// match returns the stored qErr whose target UTC second equals tPulse rounded
// to the nearest second.
func (s *qErrStore) match(tPulse time.Time) (float64, bool) {
	if s == nil {
		return 0, false
	}
	sec := tPulse.Round(time.Second).Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.entries) - 1; i >= 0; i-- {
		if s.entries[i].sec == sec {
			return s.entries[i].qErr, true
		}
	}
	return 0, false
}

// timeMsgUTCSecond converts a TimeMsg's TAI or UTC time to a whole Unix UTC second.
// For TAI times, TAI-UTC is taken as a fixed 37 s; UTC times are used directly.
func timeMsgUTCSecond(msg *gpsprot.TimeMsg) (int64, bool) {
	if !msg.TAITime.IsZero() {
		t := time.Unix(-taiMinusUTC, int64(msg.TAITime)).UTC()
		if t.Nanosecond() != 0 {
			return 0, false
		}
		return t.Unix(), true
	}
	if msg.UTCTime.IsSet() {
		ut := msg.UTCTime.Get()
		if ut.TimeOfDay >= 24*time.Hour {
			return 0, false
		}
		t := ut.SysTime().UTC()
		if t.Nanosecond() != 0 {
			return 0, false
		}
		return t.Unix(), true
	}
	return 0, false
}
