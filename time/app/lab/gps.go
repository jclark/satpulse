package lab

import (
	"math"
	"time"

	"github.com/jclark/satpulse/gps/gpsprot"
	"github.com/jclark/satpulse/gps/gpsreg"
	"github.com/jclark/satpulse/gps/lib/geopos"
)

// GPSConfig holds optional GNSS receiver settings for a channel.
// Pointer fields are used for non-zero defaults because TOML table array items
// cannot be pre-populated before decoding.
type GPSConfig struct {
	Config             bool          `toml:"config"`
	Vendor             gpsreg.Vendor `toml:"vendor"`
	Resurvey           bool          `toml:"resurvey"`
	SurveyTime         *uint32       `toml:"surveyTime"`
	SurveyAcc          *float64      `toml:"surveyAcc"`
	FixedPosECEF       geopos.ECEF   `toml:"fixedPosECEF"`
	FixedPosLLH        *[3]float64   `toml:"fixedPosLLH"`
	FixedPosAcc        *float64      `toml:"fixedPosAcc"`
	AntennaCableDelay  *float64      `toml:"antennaCableDelay"`  // nanoseconds
	AntennaCableLength *float64      `toml:"antennaCableLength"` // meters
	AntennaCableVF     *float64      `toml:"antennaCableVF"`     // velocity factor
	TimeGNSS           gpsprot.GNSS  `toml:"timeGNSS"`
	MinElevation       *float64      `toml:"minElevation"` // degrees
}

const (
	defaultSurveyTime     = uint32(2000)
	defaultAccuracy       = 20.0
	defaultAntennaCableVF = 0.66
	defaultPPSWidth       = time.Second / 10
	speedOfLight          = 0.299792458 // meters per nanosecond
	maxAntennaCableDelay  = 30000       // nanoseconds
)

// metaProps are the properties read back from a configured receiver, so that
// the metadata records its configuration and not only what had to be changed.
const metaProps = gpsprot.PropIDSignalsEnabled |
	gpsprot.PropIDMode |
	gpsprot.PropIDTimePulse |
	gpsprot.PropIDTimeGNSS |
	gpsprot.PropIDAntennaCableDelay |
	gpsprot.PropIDMinElevation

// target builds the gpsprot.ConfigTarget for an owned serial receiver.
// When Config is false it returns an empty target so nothing is probed or changed.
func (c *GPSConfig) target() (*gpsprot.ConfigTarget, error) {
	t := gpsprot.NewConfigTarget()
	if !c.Config {
		return t, nil
	}
	t.Get = metaProps
	t.Props.SetPPS(defaultPPSWidth)
	// Config is very slow on 8th gen u-blox and CASIC if NMEA is enabled.
	t.Opts.NMEAMsg.Set(gpsprot.NMEAMsgNone)
	t.Opts.PVTMsg = gpsprot.PVTMsgTimePulse | gpsprot.PVTMsgTAI
	if err := c.setMode(t); err != nil {
		return nil, err
	}
	if err := c.setTimeGNSS(&t.Props); err != nil {
		return nil, err
	}
	if err := c.setDelay(&t.Props); err != nil {
		return nil, err
	}
	if err := c.setMinElevation(&t.Props); err != nil {
		return nil, err
	}
	return t, nil
}

func (c *GPSConfig) setMode(t *gpsprot.ConfigTarget) error {
	surveyTime := defaultSurveyTime
	if c.SurveyTime != nil {
		surveyTime = *c.SurveyTime
	}
	surveyAcc := defaultAccuracy
	if c.SurveyAcc != nil {
		surveyAcc = *c.SurveyAcc
	}
	t.Opts.Survey.MinDur = time.Second * time.Duration(surveyTime)
	t.Opts.Survey.AccLimit = gpsprot.Meters(surveyAcc)
	if t.Opts.Survey.AccLimit < gpsprot.MinAccuracy {
		return configErrorf("survey accuracy %v is too small", t.Opts.Survey.AccLimit)
	}
	if c.Resurvey {
		t.Opts.Survey.Flags |= gpsprot.SurveyAgain
	}
	if c.FixedPosECEF.IsZero() && c.FixedPosLLH == nil {
		t.Opts.SetStatic = true
		return nil
	}
	if !c.FixedPosECEF.IsZero() && c.FixedPosLLH != nil {
		return configErrorf("must not specify both fixedPosECEF and fixedPosLLH")
	}
	if c.FixedPosLLH != nil {
		return c.setFixedModeLLH(&t.Props)
	}
	return c.setFixedModeECEF(&t.Props)
}

func (c *GPSConfig) setFixedModeECEF(cp *gpsprot.ConfigProps) error {
	if err := c.FixedPosECEF.CheckOnEarth(); err != nil {
		return configErrorf("%v: invalid fixed position: %w", c.FixedPosECEF, err)
	}
	var pos gpsprot.Point3D
	for i := range 3 {
		pos[i] = gpsprot.Meters(c.FixedPosECEF[i])
	}
	acc, err := c.fixedPosAcc()
	if err != nil {
		return err
	}
	cp.SetMode(gpsprot.Mode{
		Static:       true,
		PosType:      gpsprot.PosTypeECEF,
		FixedPosECEF: pos,
		FixedPosAcc:  acc,
	})
	return nil
}

func (c *GPSConfig) setFixedModeLLH(cp *gpsprot.ConfigProps) error {
	coords := c.FixedPosLLH
	lat := gpsprot.DegreesFromFloat(coords[0])
	lon := gpsprot.DegreesFromFloat(coords[1])
	height := gpsprot.Meters(coords[2])
	if lat < -90*gpsprot.Degrees || lat > 90*gpsprot.Degrees {
		return configErrorf("fixed position latitude %v out of range [-90, 90]", coords[0])
	}
	if lon < -180*gpsprot.Degrees || lon > 180*gpsprot.Degrees {
		return configErrorf("fixed position longitude %v out of range [-180, 180]", coords[1])
	}
	if height < -500*gpsprot.Meter || height > 10000*gpsprot.Meter {
		return configErrorf("fixed position height %v out of range [-500, 10000]", coords[2])
	}
	acc, err := c.fixedPosAcc()
	if err != nil {
		return err
	}
	cp.SetMode(gpsprot.Mode{
		Static:      true,
		PosType:     gpsprot.PosTypeLLH,
		FixedPosLLH: [2]gpsprot.Angle{lat, lon},
		Height:      height,
		FixedPosAcc: acc,
	})
	return nil
}

func (c *GPSConfig) fixedPosAcc() (gpsprot.Length, error) {
	v := defaultAccuracy
	if c.FixedPosAcc != nil {
		v = *c.FixedPosAcc
	}
	acc := gpsprot.Meters(v)
	if acc < gpsprot.MinAccuracy {
		return 0, configErrorf("fixed position accuracy %v is too small", v)
	}
	if acc > gpsprot.Meter*1000 {
		return 0, configErrorf("fixed position accuracy %v is too large", v)
	}
	return acc, nil
}

func (c *GPSConfig) setTimeGNSS(cp *gpsprot.ConfigProps) error {
	if c.TimeGNSS == 0 {
		return nil
	}
	if !c.TimeGNSS.IsMajor() {
		return configErrorf("time GNSS must be a major GNSS (%v is not)", c.TimeGNSS)
	}
	cp.SetTimeGNSS(c.TimeGNSS)
	return nil
}

func (c *GPSConfig) setDelay(cp *gpsprot.ConfigProps) error {
	delay := 0.0
	specified := false
	if c.AntennaCableLength != nil {
		specified = true
		vf := defaultAntennaCableVF
		if c.AntennaCableVF != nil {
			vf = *c.AntennaCableVF
		}
		if vf <= 0.0 || vf > 1.0 {
			return configErrorf("invalid GPS antenna cable velocity factor %v", vf)
		}
		delay = *c.AntennaCableLength / (speedOfLight * vf)
	}
	if c.AntennaCableDelay != nil {
		specified = true
		delay += *c.AntennaCableDelay
	}
	if !specified {
		return nil
	}
	if !(math.Abs(delay) <= maxAntennaCableDelay) {
		return configErrorf("invalid cable delay %v (cable delay is in nanoseconds)", delay)
	}
	cp.SetAntennaCableDelay(time.Duration(delay))
	return nil
}

func (c *GPSConfig) setMinElevation(cp *gpsprot.ConfigProps) error {
	if c.MinElevation == nil {
		return nil
	}
	v := *c.MinElevation
	if v < -90 || v > 90 {
		return configErrorf("minimum elevation %v out of range [-90, 90]", v)
	}
	cp.SetMinElevation(gpsprot.DegreesFromFloat(v))
	return nil
}
