package ptp

import (
	"encoding/json"
	"testing"

	"github.com/jclark/satpulse/time/lib/ptpmsg"
)

func TestTimingMetadataJSON(t *testing.T) {
	tests := []struct {
		name   string
		md     TimingMetadata
		expect string
	}{
		{
			name: "traceable",
			md: TimingMetadata{
				ClockQuality: ptpmsg.ClockQuality{
					ClockClass:              ptpmsg.ClockClassSyncPrimaryRef,
					ClockAccuracy:           ptpmsg.ClockAccuracyWithin100ns,
					OffsetScaledLogVariance: 0x4E5D,
				},
				TimeTraceable:      true,
				FrequencyTraceable: true,
				TimeSource:         ptpmsg.TimeSourceGNSS,
			},
			expect: `{"clockQuality":{"clockClass":6,"clockAccuracy":33,"offsetScaledLogVariance":20061},"timeTraceable":true,"frequencyTraceable":true,"timeSource":32}`,
		},
		{
			name: "no traceability",
			md: TimingMetadata{
				ClockQuality: ptpmsg.ClockQuality{
					ClockClass:              ptpmsg.ClockClassDefault,
					ClockAccuracy:           ptpmsg.ClockAccuracyUnknown,
					OffsetScaledLogVariance: ptpmsg.OffsetScaledLogVarianceUnknown,
				},
				TimeSource: ptpmsg.TimeSourceInternalOscillator,
			},
			expect: `{"clockQuality":{"clockClass":248,"clockAccuracy":254,"offsetScaledLogVariance":65535},"timeTraceable":false,"frequencyTraceable":false,"timeSource":160}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, err := json.Marshal(tc.md)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if string(b) != tc.expect {
				t.Errorf("got  %s\nwant %s", b, tc.expect)
			}
			var got TimingMetadata
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.md {
				t.Errorf("round trip: got %+v\nwant %+v", got, tc.md)
			}
		})
	}
}
