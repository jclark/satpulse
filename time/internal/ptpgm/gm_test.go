package ptpgm

import (
	"reflect"
	"testing"

	"github.com/jclark/satpulse/gps/ptime"
	"github.com/jclark/satpulse/time/lib/ptpmsg"
)

type recordingSetter struct {
	sets   []ptpmsg.GrandmasterSettings
	closed bool
}

func (s *recordingSetter) Set(gs ptpmsg.GrandmasterSettings) { s.sets = append(s.sets, gs) }
func (s *recordingSetter) Close()                            { s.closed = true }

func TestUpdater(t *testing.T) {
	inSyncQuality := ptpmsg.ClockQuality{
		ClockClass:              ptpmsg.ClockClassSyncPrimaryRef,
		ClockAccuracy:           ptpmsg.ClockAccuracyWithin100ns,
		OffsetScaledLogVariance: 0x4E5D,
	}
	type update struct {
		state SyncState
		leap  ptime.LeapSecondState
	}
	leap := ptime.LeapSecondState{UTCOffset: 37}
	leapTonight := ptime.LeapSecondState{UTCOffset: 37, LeapTonight: ptime.LeapSecondPositive}
	inSync := ptpmsg.GrandmasterSettings{
		ClockQuality: inSyncQuality,
		UTCOffset:    37,
		TimeFlags:    ptpmsg.CurrentUTCOffsetValid | ptpmsg.PTPTimescale | ptpmsg.TimeTraceable | ptpmsg.FrequencyTraceable,
		TimeSource:   ptpmsg.TimeSourceGNSS,
	}
	noSync := ptpmsg.GrandmasterSettings{
		ClockQuality: noSyncClockQuality,
		UTCOffset:    37,
		TimeFlags:    ptpmsg.CurrentUTCOffsetValid | ptpmsg.PTPTimescale,
		TimeSource:   ptpmsg.TimeSourceGNSS,
	}
	inSyncLeap := inSync
	inSyncLeap.TimeFlags |= ptpmsg.Leap61
	tests := []struct {
		name    string
		updates []update
		expect  []ptpmsg.GrandmasterSettings
	}{
		{
			name:    "NoSync before InSync",
			updates: []update{{NoSync, leap}, {NoSync, leapTonight}},
		},
		{
			name:    "InSync then NoSync",
			updates: []update{{NoSync, leap}, {InSync, leap}, {NoSync, leap}},
			expect:  []ptpmsg.GrandmasterSettings{inSync, noSync},
		},
		{
			name:    "unchanged",
			updates: []update{{InSync, leap}, {InSync, leap}},
			expect:  []ptpmsg.GrandmasterSettings{inSync},
		},
		{
			name:    "leap second state",
			updates: []update{{InSync, leap}, {InSync, leapTonight}, {InSync, leapTonight}, {InSync, leap}},
			expect:  []ptpmsg.GrandmasterSettings{inSync, inSyncLeap, inSync},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &recordingSetter{}
			u := NewUpdater(Config{InSyncClockQuality: inSyncQuality}, s)
			for _, up := range tc.updates {
				u.Update(up.state, up.leap)
			}
			u.Close()
			if !reflect.DeepEqual(s.sets, tc.expect) {
				t.Errorf("got  %+v\nwant %+v", s.sets, tc.expect)
			}
			if !s.closed {
				t.Errorf("setter not closed")
			}
		})
	}
}
