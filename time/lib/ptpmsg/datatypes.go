package ptpmsg

// This file provides some data types defined in the standard.

import (
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jclark/satpulse/gps/ptime"
)

type ClockIdentity [8]byte

func AnyClockIdentity() ClockIdentity {
	return ClockIdentity([8]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
}

// IsZero reports whether id is all zeros.
func (id ClockIdentity) IsZero() bool {
	return id == ClockIdentity{}
}

// String returns id as three dot-separated groups of hex digits, such as
// 001122.fffe.334455.
func (id ClockIdentity) String() string {
	return fmt.Sprintf("%02x%02x%02x.%02x%02x.%02x%02x%02x",
		id[0], id[1], id[2], id[3], id[4], id[5], id[6], id[7])
}

// MarshalText returns id in the text format of String.
func (id ClockIdentity) MarshalText() ([]byte, error) {
	return []byte(id.String()), nil
}

// UnmarshalText parses text with ParseClockIdentity.
func (id *ClockIdentity) UnmarshalText(text []byte) error {
	parsed, err := ParseClockIdentity(string(text))
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

// ParseClockIdentity parses a clockIdentity in the format of
// ClockIdentity.String, such as 001122.fffe.334455.
func ParseClockIdentity(s string) (ClockIdentity, error) {
	var id ClockIdentity
	parts := strings.Split(s, ".")
	if len(parts) != 3 || len(parts[0]) != 6 || len(parts[1]) != 4 || len(parts[2]) != 6 {
		return id, fmt.Errorf("invalid clockIdentity %q: expected xxxxxx.xxxx.xxxxxx", s)
	}
	if _, err := hex.Decode(id[:], []byte(strings.Join(parts, ""))); err != nil {
		return id, fmt.Errorf("invalid clockIdentity %q: %w", s, err)
	}
	return id, nil
}

// ClockIdentityFromMAC derives a PTP ClockIdentity from an EUI-48 (6-byte) or
// EUI-64 (8-byte) MAC address as IEEE 1588-2008 7.5.2.2.2 specifies. For
// EUI-48 a:b:c:d:e:f, this produces a:b:c:ff:fe:d:e:f.
func ClockIdentityFromMAC(mac []byte) (ClockIdentity, error) {
	var id ClockIdentity
	switch len(mac) {
	case 6:
		id[0], id[1], id[2] = mac[0], mac[1], mac[2]
		id[3], id[4] = 0xff, 0xfe
		id[5], id[6], id[7] = mac[3], mac[4], mac[5]
		return id, nil
	case 8:
		copy(id[:], mac)
		return id, nil
	default:
		return id, fmt.Errorf("invalid MAC address length %d", len(mac))
	}
}

// ClockIdentityFromNUI derives a PTP ClockIdentity from a 6-byte or 8-byte
// MAC address as IEEE 1588-2019 specifies. A 6-byte NUI-48 is followed by
// the 2 octets of ext, which the implementer chooses so that the identity is
// unique; an 8-byte NUI-64 is used as it is.
func ClockIdentityFromNUI(mac []byte, ext [2]byte) (ClockIdentity, error) {
	var id ClockIdentity
	switch len(mac) {
	case 6:
		copy(id[:], mac)
		id[6], id[7] = ext[0], ext[1]
		return id, nil
	case 8:
		copy(id[:], mac)
		return id, nil
	default:
		return id, fmt.Errorf("invalid MAC address length %d", len(mac))
	}
}

// Timestamp represents an IEEE 1588 Timestamp (48-bit seconds + 32-bit nanoseconds).
type Timestamp struct {
	SecondsMSB  uint16
	SecondsLSB  uint32
	Nanoseconds uint32
}

// TimestampFromTime converts a ptime.Time (nanoseconds since 1970-01-01T00:00:00 TAI)
// to a PTP Timestamp. Non-positive values return the zero Timestamp.
func TimestampFromTime(t ptime.Time) Timestamp {
	if t <= 0 {
		return Timestamp{}
	}
	ns := uint64(t)
	sec := ns / 1_000_000_000
	nsec := uint32(ns % 1_000_000_000)
	return Timestamp{
		SecondsMSB:  uint16(sec >> 32),
		SecondsLSB:  uint32(sec),
		Nanoseconds: nsec,
	}
}

// Seconds returns the 48-bit seconds field of the Timestamp.
func (ts Timestamp) Seconds() uint64 {
	return uint64(ts.SecondsMSB)<<32 | uint64(ts.SecondsLSB)
}

// Time converts a PTP Timestamp to ptime.Time.
func (ts Timestamp) Time() ptime.Time {
	return ptime.Time(ts.Seconds()*1_000_000_000 + uint64(ts.Nanoseconds))
}

type PortIdentity struct {
	ClockIdentity ClockIdentity
	PortNumber    uint16
}

func AnyPortIdentity() PortIdentity {
	return PortIdentity{AnyClockIdentity(), 0xffff}
}

type ClockQuality struct {
	ClockClass              uint8         `json:"clockClass"` // in the PTP standard this is not an enumeration
	ClockAccuracy           ClockAccuracy `json:"clockAccuracy"`
	OffsetScaledLogVariance uint16        `json:"offsetScaledLogVariance"`
}

type ClockAccuracy uint8

const OffsetScaledLogVarianceUnknown = 0xffff

const (
	ClockClassSyncPrimaryRef = 6
	ClockClassHoldover       = 7
	ClockClassDegradedA      = 52
	ClockClassDegradedB      = 187
	ClockClassDefault        = 248
	ClockClassSlaveOnly      = 255
)

const (
	ClockAccuracyWithin1ps ClockAccuracy = 0x17 + iota
	ClockAccuracyWithin2point5ps
	ClockAccuracyWithin10ps
	ClockAccuracyWithin25ps
	ClockAccuracyWithin100ps
	ClockAccuracyWithin250ps
	ClockAccuracyWithin1ns
	ClockAccuracyWithin2point5ns
	ClockAccuracyWithin10ns
	ClockAccuracyWithin25ns
	ClockAccuracyWithin100ns
	ClockAccuracyWithin250ns
	ClockAccuracyWithin1us
	ClockAccuracyWithin2point5us
	ClockAccuracyWithin10us
	ClockAccuracyWithin25us
	ClockAccuracyWithin100us
	ClockAccuracyWithin250us
	ClockAccuracyWithin1ms
	ClockAccuracyWithin2point5ms
	ClockAccuracyWithin10ms
	ClockAccuracyWithin25ms
	ClockAccuracyWithin100ms
	ClockAccuracyWithin250ms
	ClockAccuracyWithin1s
	ClockAccuracyWithin10s
	ClockAccuracyGreater10s
	ClockAccuracyUnknown = 0xFE
)

type scaledTime struct {
	significand uint8
	exponent    uint8
}

var clockAccuracyWithin = []scaledTime{
	{1, 12},
	{25, 13},
	{10, 12},
	{25, 12},
	{100, 12},
	{250, 12},
	{1, 9},
	{25, 10},
	{10, 9},
	{25, 9},
	{100, 9},
	{250, 9},
	{1, 6},
	{25, 7},
	{10, 6},
	{25, 6},
	{100, 6},
	{250, 6},
	{1, 3},
	{25, 4},
	{10, 3},
	{25, 3},
	{100, 3},
	{250, 3},
	{1, 0},
	{10, 0},
}

// DurationToClockAccuracy converts a time.Duration to the appropriate ClockAccuracy value,
// rounding up to the next available accuracy level.
// Returns 0 for durations <= 0 or > 10s.
func DurationToClockAccuracy(d time.Duration) ClockAccuracy {
	if d <= 0 {
		return 0
	}
	nanos := d.Nanoseconds()
	for i, st := range clockAccuracyWithin {
		thresholdNanos := float64(st.significand) * float64(time.Second) * math.Pow10(-int(st.exponent))
		if float64(nanos) <= thresholdNanos {
			return ClockAccuracy(int(ClockAccuracyWithin1ps) + i)
		}
	}
	return 0
}

func (a ClockAccuracy) String() string {
	return fmt.Sprintf("0x%02X", uint8(a))
}

func (a ClockAccuracy) Description() string {
	if len(clockAccuracyWithin) != int(ClockAccuracyGreater10s-ClockAccuracyWithin1ps) {
		panic("clockAccuracyWithin array is not correct")
	}
	if a >= ClockAccuracyWithin1ps && a < ClockAccuracyGreater10s {
		st := clockAccuracyWithin[a-ClockAccuracyWithin1ps]
		units := []string{"s", "ms", "us", "ns", "ps"}
		exp := st.exponent
		if exp%3 != 0 {
			exp++
			return fmt.Sprintf("<=%.1f%s", float64(st.significand)/10, units[exp/3])
		}
		return fmt.Sprintf("<=%d%s", st.significand, units[exp/3])
	}
	switch a {
	case ClockAccuracyUnknown:
		return "unknown"
	case ClockAccuracyGreater10s:
		return ">10s"
	}
	return "reserved"
}

type TimeInterval int64

func (ti TimeInterval) Duration() time.Duration {
	scaledNanos := int64(ti)
	nanos := scaledNanos >> 16
	frac := scaledNanos & 0xffff
	if frac > 0x8000 {
		nanos++
	}
	return time.Duration(nanos)
}

func (ti TimeInterval) Nanos() float64 {
	return float64(int64(ti)) / 65536.0
}

func (ti TimeInterval) String() string {
	return fmt.Sprintf("%0.1f", ti.Nanos())
}

// AdevToOffsetScaledLogVariance converts Allan Deviation (dimensionless) to the
// IEEE 1588-2019 "offsetScaledLogVariance" (uint16).
//
// tau is the averaging time in seconds (standard PTP default is 1.0 second);
// it must be finite and positive.
// Allan deviation is numerically in seconds when tau=1.0 (e.g. of the order of 1e-9 for nanosecond-level stability).
// This is for a non-dynamic estimate of offsetScaledLogVariance,
// so no hysteresis requirement is applied.
func AdevToOffsetScaledLogVariance(adev, tau float64) uint16 {
	if adev <= 0 || math.IsNaN(adev) || math.IsInf(adev, 0) {
		return OffsetScaledLogVarianceUnknown
	}
	if tau <= 0 || math.IsNaN(tau) || math.IsInf(tau, 0) {
		panic("invalid tau value")
	}
	// Calculate PTP Variance from adev and tau
	//    sigma_ptp^2 = (tau^2 / 3) * sigma_adev^2
	ptpVariance := (adev * adev) * (tau * tau) / 3.0

	// Handle Zero/Underflow (Log2(0) is -Inf)
	//    Spec Note 2 says min representable is ~2^-128.
	minVar := math.Pow(2, -128)
	if ptpVariance <= minVar {
		return 0x0000 // Minimum representable (Best possible quality)
	}

	// Log Base 2
	logVar := math.Log2(ptpVariance)

	// Scale by 2^8 (256)
	scaled := logVar * 256.0

	// Convert to an integer
	scaled = math.Round(scaled)

	// Apply 0x8000 offset
	offsetScaled := scaled + 0x8000

	// Clamp to range of uint16
	//    0xFFFF is use for both unknown and values too large to be represented.
	if offsetScaled >= 0xFFFF {
		return 0xFFFF
	}
	if offsetScaled < 0 {
		return 0x0000
	}

	return uint16(offsetScaled)
}

// Same as low byte (second octet) of FlagField in the header
type TimeFlags uint8

const (
	Leap61 TimeFlags = 1 << iota
	Leap59
	CurrentUTCOffsetValid
	PTPTimescale
	TimeTraceable
	FrequencyTraceable
	SynchronizationUncertain
)

type TimeSource uint8

const (
	TimeSourceAtomicClock        TimeSource = 0x10
	TimeSourceGNSS               TimeSource = 0x20
	TimeSourceTerrestrialRadio   TimeSource = 0x30
	TimeSourceSerialTimeCode     TimeSource = 0x39
	TimeSourcePTP                TimeSource = 0x40
	TimeSourceNTP                TimeSource = 0x50
	TimeSourceHandSet            TimeSource = 0x60
	TimeSourceOther              TimeSource = 0x90
	TimeSourceInternalOscillator TimeSource = 0xA0
	TimeSourceReserved           TimeSource = 0xFF
)

// String returns the TimeSource as a hex value.
func (s TimeSource) String() string {
	return fmt.Sprintf("0x%02X", uint8(s))
}

// Description returns a human-readable name for the TimeSource.
func (s TimeSource) Description() string {
	switch s {
	case TimeSourceAtomicClock:
		return "atomic clock"
	case TimeSourceGNSS:
		return "GNSS"
	case TimeSourceTerrestrialRadio:
		return "terrestrial radio"
	case TimeSourceSerialTimeCode:
		return "serial time code"
	case TimeSourcePTP:
		return "PTP"
	case TimeSourceNTP:
		return "NTP"
	case TimeSourceHandSet:
		return "hand set"
	case TimeSourceOther:
		return "other"
	case TimeSourceInternalOscillator:
		return "internal oscillator"
	}
	return "unknown"
}

// GrandmasterSettings holds the members of defaultDS and timePropertiesDS
// that a grandmaster advertises and that depend on the state of its time source.
// It has the layout of the GRANDMASTER_SETTINGS_NP management TLV of linuxptp.
type GrandmasterSettings struct {
	ClockQuality ClockQuality
	UTCOffset    int16
	TimeFlags    TimeFlags
	TimeSource   TimeSource
}
