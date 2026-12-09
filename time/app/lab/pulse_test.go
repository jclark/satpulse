package lab

import (
	"testing"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
)

func TestPulseTrackerRateScaling(t *testing.T) {
	pt := newPulseTracker()
	baseSys := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	basePHC := ptime.Unix(1000, 0)

	// Simulate a PHC running +200 ppm faster than system clock:
	// 1.000000 s system time = 1.000200 s PHC time.
	// Suppose cross-timestamp is read 10 ms (PHC) after the pulse:
	// scaled lag = 10_000_000 ns / 1.0002 = 9_998_000 ns (2000 ns less than unscaled).
	lagPHC := 10 * time.Millisecond

	// Pulse 1 at t=0
	ts1 := basePHC
	pair1 := clockPair{
		phc:       ts1.Add(lagPHC),
		sys:       baseSys.Add(9998 * time.Microsecond),
		precision: 5 * time.Nanosecond,
	}
	_, _, stepped := pt.update(ts1, pair1)
	if stepped {
		t.Fatal("unexpected step on pulse 1")
	}

	// Pulse 2 at t=1s
	ts2 := basePHC.Add(1_000_200_000 * time.Nanosecond)
	pair2 := clockPair{
		phc:       ts2.Add(lagPHC),
		sys:       baseSys.Add(time.Second + 9998*time.Microsecond),
		precision: 5 * time.Nanosecond,
	}
	tPulse2, _, stepped := pt.update(ts2, pair2)
	if stepped {
		t.Fatal("unexpected step on pulse 2")
	}
	want2 := baseSys.Add(time.Second)
	if diff := tPulse2.Sub(want2); diff < -2*time.Nanosecond || diff > 2*time.Nanosecond {
		t.Errorf("tPulse2 = %v, want %v (diff %v)", tPulse2, want2, diff)
	}
}

func TestPulseTrackerMultiChannelBurstDoesNotCorruptScale(t *testing.T) {
	pt := newPulseTracker()
	baseSys := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	basePHC := ptime.Unix(500, 0)

	// Establish baseline over 1s with exact 1:1 clocks.
	pt.update(basePHC, clockPair{phc: basePHC.Add(time.Millisecond), sys: baseSys.Add(time.Millisecond), precision: 5 * time.Nanosecond})
	pt.update(basePHC.Add(time.Second), clockPair{phc: basePHC.Add(time.Second + time.Millisecond), sys: baseSys.Add(time.Second + time.Millisecond), precision: 5 * time.Nanosecond})

	// Second channel pulse arrives 2 ms later with 20 us of sysOffset noise.
	// Because dS = 2 ms < minFreqInterval, scale must stay at 1.0 instead of jumping by 10,000 ppm.
	tsBurst := basePHC.Add(time.Second + 2*time.Millisecond)
	pairBurst := clockPair{
		phc:       tsBurst.Add(time.Millisecond),
		sys:       baseSys.Add(time.Second + 3*time.Millisecond + 20*time.Microsecond),
		precision: 10 * time.Microsecond,
	}
	_, _, stepped := pt.update(tsBurst, pairBurst)
	if stepped {
		t.Fatal("unexpected step on burst")
	}
	if pt.scale != 1.0 {
		t.Errorf("scale changed during short burst: got %v, want 1.0", pt.scale)
	}
}

func TestPulseTrackerStepDetection(t *testing.T) {
	pt := newPulseTracker()
	baseSys := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	basePHC := ptime.Unix(2000, 0)

	pt.update(basePHC, clockPair{phc: basePHC, sys: baseSys, precision: 5 * time.Nanosecond})
	pt.update(basePHC.Add(time.Second), clockPair{phc: basePHC.Add(time.Second), sys: baseSys.Add(time.Second), precision: 5 * time.Nanosecond})

	// Forward step of +5 ms on the PHC
	tsStep := basePHC.Add(2*time.Second + 5*time.Millisecond)
	_, step, stepped := pt.update(tsStep, clockPair{phc: tsStep, sys: baseSys.Add(2 * time.Second), precision: 5 * time.Nanosecond})
	if !stepped {
		t.Fatal("expected forward step to be detected")
	}
	if step != 5*time.Millisecond {
		t.Errorf("step = %v, want 5ms", step)
	}

	// Next normal second after step should not trigger another step.
	tsNext := tsStep.Add(time.Second)
	_, _, stepped = pt.update(tsNext, clockPair{phc: tsNext, sys: baseSys.Add(3 * time.Second), precision: 5 * time.Nanosecond})
	if stepped {
		t.Error("unexpected step on normal second after recovery")
	}

	// Backward step of -2 s on the PHC
	tsBack := tsNext.Add(-2 * time.Second)
	_, step, stepped = pt.update(tsBack, clockPair{phc: tsBack, sys: baseSys.Add(4 * time.Second), precision: 5 * time.Nanosecond})
	if !stepped {
		t.Fatal("expected backward step to be detected")
	}
	if step >= 0 {
		t.Errorf("expected negative step duration, got %v", step)
	}
}
