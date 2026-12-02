package ptpgm

import (
	"time"

	"github.com/jclark/satpulse/gps/ptime"
	"github.com/jclark/satpulse/time/lib/pmc"
	"github.com/jclark/satpulse/time/lib/ptpmsg"
)

const updateRetryInterval = 30 * time.Second

type Config struct {
	InSyncClockQuality ptpmsg.ClockQuality
}

// UpdateRequest asks a worker such as PTP4LWorker to send props to the
// PTP instance acting as grandmaster, and to reply on resp.
type UpdateRequest struct {
	props Props
	resp  chan<- Props
}

// Updater tracks the properties the grandmaster should advertise and sends
// them, with retries, through a worker that updates the grandmaster.
type Updater struct {
	target               Props
	lastAttempt          *Props
	lastAttemptConfirmed bool
	respCh               chan Props           // maybe nil
	updateCh             chan<- UpdateRequest // never nil
	clockQual            ptpmsg.ClockQuality
	nextRetry            time.Time
}

// Props holds the properties the grandmaster should advertise.
type Props struct {
	ptime.LeapSecondState
	ptpmsg.ClockQuality
	TimeFlags ptpmsg.TimeFlags
}

// SyncState represents the current synchronization status
type SyncState int

const (
	NoSync SyncState = iota // Clock is not synchronized
	InSync                  // Clock is synchronized
)

// String returns a human-readable representation of the sync state
func (s SyncState) String() string {
	switch s {
	case NoSync:
		return "out of sync"
	case InSync:
		return "in sync"
	default:
		return "unknown"
	}
}

// NewUpdater creates a new Updater with the given configuration.
func NewUpdater(cfg Config) (*Updater, <-chan UpdateRequest) {
	updateCh := make(chan UpdateRequest, 1)
	u := &Updater{
		updateCh:  updateCh,
		clockQual: cfg.InSyncClockQuality,
	}
	u.SetClockSync(NoSync)
	return u, updateCh
}

// Close sends the current target after any older update and closes the worker channel.
func (u *Updater) Close() {
	if u.respCh != nil && u.lastAttempt != nil && u.target == *u.lastAttempt {
		close(u.updateCh)
		return
	}
	if u.respCh != nil {
		u.waitResponse()
	}
	if u.needsUpdate() {
		u.send()
	}
	close(u.updateCh)
}

// Update sets the target properties and sends them unless a request is in
// flight or the target matches the last attempt. A NoSync target is not sent
// before the first InSync one. A target that is not sent now is sent by a
// later Update or Retry.
func (u *Updater) Update(state SyncState, leap ptime.LeapSecondState) {
	u.target.LeapSecondState = leap
	u.SetClockSync(state)
	u.handleResponse()
	if u.respCh != nil {
		return
	}
	if u.lastAttempt == nil {
		if state == NoSync {
			return
		}
	} else if u.target == *u.lastAttempt {
		return
	}
	u.send()
}

// RetryDue reports whether it is time to retry updating the grandmaster.
func (u *Updater) RetryDue(now time.Time) bool {
	u.handleResponse()
	if u.respCh != nil || !u.needsUpdate() {
		return false
	}
	if u.target != *u.lastAttempt {
		return true
	}
	if u.nextRetry.IsZero() {
		u.nextRetry = now.Add(updateRetryInterval)
		return false
	}
	if now.Before(u.nextRetry) {
		return false
	}
	return true
}

// Retry sends the current target after RetryDue reports that it is due.
func (u *Updater) Retry() {
	if u.respCh == nil && u.needsUpdate() {
		u.send()
	}
}

func (u *Updater) needsUpdate() bool {
	return u.lastAttempt != nil &&
		(u.target != *u.lastAttempt || !u.lastAttemptConfirmed)
}

func (u *Updater) send() {
	respCh := make(chan Props, 1)
	props := u.target
	select {
	case u.updateCh <- UpdateRequest{props: props, resp: respCh}:
	default:
		// callers only send once the previous response has been collected
		panic("grandmaster update channel full")
	}
	u.lastAttempt = &props
	u.lastAttemptConfirmed = false
	u.respCh = respCh
	u.nextRetry = time.Time{}
}

func (u *Updater) waitResponse() {
	_, u.lastAttemptConfirmed = <-u.respCh
	u.respCh = nil
}

func (u *Updater) handleResponse() {
	if u.respCh == nil {
		return
	}
	select {
	case _, ok := <-u.respCh:
		u.lastAttemptConfirmed = ok
		u.respCh = nil
	default:
	}
}

// SetClockSync sets the target clock quality and time flags for syncState,
// keeping the target's leap second state.
func (u *Updater) SetClockSync(syncState SyncState) {
	u.target.SetClock(u.clockQuality(syncState))
	u.target.TimeFlags = ptpmsg.CurrentUTCOffsetValid | ptpmsg.PTPTimescale | leapFlags(u.target.LeapTonight)
	if syncState == InSync {
		u.target.TimeFlags |= ptpmsg.TimeTraceable | ptpmsg.FrequencyTraceable
	}
}

var noSyncClockQuality = ptpmsg.ClockQuality{
	ClockClass:              ptpmsg.ClockClassDegradedA,
	ClockAccuracy:           ptpmsg.ClockAccuracyUnknown,
	OffsetScaledLogVariance: ptpmsg.OffsetScaledLogVarianceUnknown,
}

func (u *Updater) clockQuality(syncState SyncState) ptpmsg.ClockQuality {
	if syncState == InSync {
		return u.clockQual
	}
	return noSyncClockQuality
}

func (props *Props) SetClock(cq ptpmsg.ClockQuality) {
	props.ClockQuality = cq
}

func (props *Props) Settings() pmc.GrandmasterSettings {
	return pmc.GrandmasterSettings{
		ClockQuality: props.ClockQuality,
		UTCOffset:    props.UTCOffset,
		TimeFlags:    props.TimeFlags,
		TimeSource:   ptpmsg.TimeSourceGNSS,
	}
}

func leapFlags(leapTonight ptime.LeapSecondKind) ptpmsg.TimeFlags {
	switch leapTonight {
	case ptime.LeapSecondPositive:
		return ptpmsg.Leap61
	case ptime.LeapSecondNegative:
		return ptpmsg.Leap59
	}
	return 0
}
