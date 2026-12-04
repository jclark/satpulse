package ptpgm

import (
	"github.com/jclark/satpulse/gps/ptime"
	"github.com/jclark/satpulse/time/lib/ptpmsg"
)

type Config struct {
	InSyncClockQuality ptpmsg.ClockQuality
}

// Setter sets the settings advertised by the PTP instance acting as
// grandmaster, using a protocol specific to the PTP implementation.
// Set must not block. Close finishes with the last settings passed to Set,
// as the protocol requires, and then releases the Setter's resources.
type Setter interface {
	Set(gs ptpmsg.GrandmasterSettings)
	Close()
}

// Updater produces the grandmaster settings for the synchronization state
// and passes them to a Setter when they change.
type Updater struct {
	setter    Setter
	clockQual ptpmsg.ClockQuality
	last      ptpmsg.GrandmasterSettings
	started   bool // whether settings have been passed to setter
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

// NewUpdater creates a new Updater that passes settings to s.
func NewUpdater(cfg Config, s Setter) *Updater {
	return &Updater{setter: s, clockQual: cfg.InSyncClockQuality}
}

// Update produces the settings for state and leap, and passes them to the
// Setter unless they are the same as the last settings passed.
// NoSync settings are not passed before the first InSync ones.
func (u *Updater) Update(state SyncState, leap ptime.LeapSecondState) {
	if !u.started && state == NoSync {
		return
	}
	gs := u.settings(state, leap)
	if u.started && gs == u.last {
		return
	}
	u.last, u.started = gs, true
	u.setter.Set(gs)
}

// Close closes the Setter.
func (u *Updater) Close() {
	u.setter.Close()
}

var noSyncClockQuality = ptpmsg.ClockQuality{
	ClockClass:              ptpmsg.ClockClassDegradedA,
	ClockAccuracy:           ptpmsg.ClockAccuracyUnknown,
	OffsetScaledLogVariance: ptpmsg.OffsetScaledLogVarianceUnknown,
}

func (u *Updater) settings(state SyncState, leap ptime.LeapSecondState) ptpmsg.GrandmasterSettings {
	gs := ptpmsg.GrandmasterSettings{
		ClockQuality: noSyncClockQuality,
		UTCOffset:    leap.UTCOffset,
		TimeFlags:    ptpmsg.CurrentUTCOffsetValid | ptpmsg.PTPTimescale | leapFlags(leap.LeapTonight),
		TimeSource:   ptpmsg.TimeSourceGNSS,
	}
	if state == InSync {
		gs.ClockQuality = u.clockQual
		gs.TimeFlags |= ptpmsg.TimeTraceable | ptpmsg.FrequencyTraceable
	}
	return gs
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

// putLatest puts v in mailbox, a channel with capacity 1, replacing any value
// its receiver has not yet taken. Its caller must be the only sender.
func putLatest[T any](mailbox chan T, v T) {
	for {
		select {
		case mailbox <- v:
			return
		case <-mailbox:
		}
	}
}
