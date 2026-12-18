package ptime

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// SubnanoTime represents a TAI time with subnanosecond resolution.
type SubnanoTime struct {
	Nano     Time    // time rounded to the nearest nanosecond, ties upwards
	NanoFrac float64 // signed correction in nanoseconds in [-0.5, 0.5)
}

// String returns decimal seconds rounded to picoseconds. Whole nanoseconds
// retain the nine decimal places used by Time.
func (t SubnanoTime) String() string {
	// Split off seconds before scaling to avoid overflowing an epoch time.
	sec := t.Nano / 1e9
	ps := int64(t.Nano%1e9)*1000 + int64(math.Round(t.NanoFrac*1000))
	sign := ""
	if sec < 0 || sec == 0 && ps < 0 {
		sign = "-"
		sec, ps = -sec, -ps
	}
	if ps < 0 {
		sec--
		ps += 1e12
	}
	if ps%1000 == 0 {
		return fmt.Sprintf("%s%d.%09d", sign, sec, ps/1000)
	}
	return fmt.Sprintf("%s%d.%012d", sign, sec, ps)
}

func (t SubnanoTime) MarshalText() ([]byte, error) {
	return []byte(t.String()), nil
}

// UnmarshalText accepts decimal seconds with up to twelve fractional digits.
func (t *SubnanoTime) UnmarshalText(data []byte) error {
	s, neg := strings.CutPrefix(string(data), "-")
	sec, frac, dot := strings.Cut(s, ".")
	if sec == "" || dot && frac == "" || len(frac) > 12 {
		return fmt.Errorf("invalid subnanosecond time %q", data)
	}
	frac += "000000000000"[len(frac):]
	ns, err := strconv.ParseUint(sec+frac[:9], 10, 64)
	if err != nil || ns > 1<<63 {
		return fmt.Errorf("invalid subnanosecond time %q", data)
	}
	pico, err := strconv.ParseUint(frac[9:], 10, 16)
	if err != nil {
		return fmt.Errorf("invalid subnanosecond time %q", data)
	}
	ps := int64(pico)
	// Round the magnitude up at a positive tie and down at a negative tie.
	if ps > 500 || ps == 500 && !neg {
		ns++
		ps -= 1000
	}
	if ns > 1<<63 || ns == 1<<63 && !neg {
		return fmt.Errorf("subnanosecond time out of range %q", data)
	}
	nano := Time(ns)
	if neg {
		nano, ps = -nano, -ps
	}
	*t = SubnanoTime{Nano: nano, NanoFrac: float64(ps) / 1000}
	return nil
}

func (t SubnanoTime) IsZero() bool {
	return t.Nano == 0 && t.NanoFrac == 0
}
