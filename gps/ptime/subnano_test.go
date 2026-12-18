package ptime

import (
	"math"
	"testing"
)

func TestSubnanoText(t *testing.T) {
	for _, tc := range []struct {
		value SubnanoTime
		text  string
	}{
		{SubnanoTime{}, "0.000000000"},
		{SubnanoTime{101, -0.375}, "0.000000100625"},
		{SubnanoTime{101, -0.5}, "0.000000100500"},
		{SubnanoTime{1e9, -0.25}, "0.999999999750"},
		{SubnanoTime{0, -0.125}, "-0.000000000125"},
		{SubnanoTime{-1e9, 0.125}, "-0.999999999875"},
		{SubnanoTime{0, -0.5}, "-0.000000000500"},
		{SubnanoTime{math.MaxInt64, 0.125}, "9223372036.854775807125"},
		{SubnanoTime{math.MinInt64, -0.5}, "-9223372036.854775808500"},
	} {
		b, err := tc.value.MarshalText()
		if err != nil || string(b) != tc.text {
			t.Errorf("marshal %#v: got %q, %v, want %s", tc.value, b, err, tc.text)
		}
		var got SubnanoTime
		if err := got.UnmarshalText([]byte(tc.text)); err != nil || got != tc.value || got.IsZero() != (tc.value == SubnanoTime{}) {
			t.Errorf("parse %s: got %#v, %v, want %#v", tc.text, got, err, tc.value)
		}
	}
}

func TestSubnanoRounding(t *testing.T) {
	for _, tc := range []struct {
		frac float64
		text string
	}{
		{-0.0004, "1700000000.000000000"},
		{-0.0006, "1699999999.999999999999"},
		{0.4999, "1700000000.000000000500"},
		{0.1234, "1700000000.000000000123"},
	} {
		v := SubnanoTime{1700000000e9, tc.frac}
		if got := v.String(); got != tc.text {
			t.Errorf("%#v: got %s, want %s", v, got, tc.text)
		}
	}
}

func TestSubnanoInvalid(t *testing.T) {
	for _, s := range []string{"", ".123", "1.", "1.123456789+12", "1.2.3", "1.1234567890123", "9223372036.854775807500", "-9223372036.854775808501"} {
		var v SubnanoTime
		if v.UnmarshalText([]byte(s)) == nil {
			t.Errorf("accepted %q", s)
		}
	}
}
