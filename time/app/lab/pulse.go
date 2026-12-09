package lab

import (
	"math"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
)

// clockPair is a simultaneous reading of the PHC and system clocks.
type clockPair struct {
	phc       ptime.Time
	sys       time.Time
	precision time.Duration
}

const (
	// minFreqInterval is the minimum elapsed system time between two pairs used to
	// compute the relative frequency of the PHC and system clocks. This prevents
	// short-baseline noise when pulses on different channels arrive milliseconds apart.
	minFreqInterval = 500 * time.Millisecond
	// maxRelFreqOffset rejects implausible relative rates (1%) when updating scale.
	maxRelFreqOffset = 0.01
	// stepBaseThreshold is the minimum residual between observed and expected PHC
	// advance before reporting a PHC step.
	stepBaseThreshold = 500 * time.Microsecond
	// stepDriftAllowance allows 50 ppm of unmodeled oscillator drift over long gaps.
	stepDriftAllowance = 50e-6
	// firstIntervalFreqAllowance allows up to 1000 ppm initial frequency error
	// before a baseline relative rate has been measured.
	firstIntervalFreqAllowance = 1000e-6
)

// pulseTracker estimates tPulse from PHC/system clock pairs and detects PHC steps.
type pulseTracker struct {
	hasLast  bool
	lastPair clockPair
	hasRef   bool
	refPair  clockPair
	hasScale bool
	scale    float64 // dSys / dPHC
}

func newPulseTracker() *pulseTracker {
	return &pulseTracker{scale: 1.0}
}

// update incorporates a new PHC/system pair taken immediately after reading
// pulse timestamp ts. It returns the estimated system time of the pulse, and
// if a PHC step was detected since the previous pair, the step magnitude and true.
func (pt *pulseTracker) update(ts ptime.Time, cur clockPair) (tPulse time.Time, step time.Duration, stepped bool) {
	if pt.hasLast {
		step, stepped = pt.checkStep(cur)
	}
	if stepped {
		pt.refPair = cur
		pt.hasRef = true
		pt.hasScale = false
	} else if pt.hasRef {
		dS := cur.sys.Sub(pt.refPair.sys)
		dP := cur.phc.Sub(pt.refPair.phc)
		if dS >= minFreqInterval && dP > 0 {
			s := float64(dS) / float64(dP)
			if math.Abs(s-1.0) < maxRelFreqOffset {
				pt.scale = s
				pt.hasScale = true
				pt.refPair = cur
			}
		}
	} else {
		pt.refPair = cur
		pt.hasRef = true
	}
	pt.lastPair = cur
	pt.hasLast = true

	lagPHC := cur.phc.Sub(ts)
	lagSys := time.Duration(math.Round(float64(lagPHC) * pt.scale))
	tPulse = cur.sys.Add(-lagSys).UTC()
	return tPulse, step, stepped
}

func (pt *pulseTracker) checkStep(cur clockPair) (time.Duration, bool) {
	dS := float64(cur.sys.Sub(pt.lastPair.sys))
	dP := float64(cur.phc.Sub(pt.lastPair.phc))
	if dP < 0 {
		return time.Duration(math.Round(dP - dS)), true
	}
	var expectedDP, allowance float64
	if pt.hasScale {
		expectedDP = dS / pt.scale
		allowance = stepDriftAllowance
	} else {
		expectedDP = dS
		allowance = firstIntervalFreqAllowance
	}
	diff := dP - expectedDP
	precTerm := float64(10 * (pt.lastPair.precision + cur.precision))
	threshold := float64(stepBaseThreshold) + allowance*math.Abs(dS) + precTerm
	if math.Abs(diff) > threshold {
		return time.Duration(math.Round(diff)), true
	}
	return 0, false
}
