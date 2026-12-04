// Package ptp implements the subset of the IEEE 1588 Precision Time Protocol
// that SatPulse's PTP server uses, with the message types of ptpmsg.
package ptp

import "github.com/jclark/satpulse/time/lib/ptpmsg"

// TimingMetadata holds the values of a grandmaster's data sets that
// depend on the state of its time source (IEEE 1588-2019 7.6.6): the
// timing metadata that the time source provides.
//
// The names are those of defaultDS.clockQuality (8.2.1.3.1) and of the
// timePropertiesDS members (8.2.4). It leaves out the UTC offset and the
// leap flags, which the server fixes. Its JSON encoding is what satpulsed
// sends to a PTP server over a Unix stream socket, one value per line.
type TimingMetadata struct {
	ClockQuality       ptpmsg.ClockQuality `json:"clockQuality"`
	TimeTraceable      bool                `json:"timeTraceable"`
	FrequencyTraceable bool                `json:"frequencyTraceable"`
	TimeSource         ptpmsg.TimeSource   `json:"timeSource"`
}
