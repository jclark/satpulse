//go:build linux

package ptpcmd

import (
	"testing"
	"time"
)

func TestDecode(t *testing.T) {
	b, err := testSync(0, [8]byte{1, 2, 3, 4, 5, 6, 0x54, 0x53}, 7).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	tread := time.Date(2026, 12, 3, 1, 2, 3, 456789000, time.UTC)
	tests := []struct {
		name   string
		data   []byte
		expect string
	}{
		{
			name:   "Sync",
			data:   b,
			expect: "01:02:03.456789000 port=319 source=192.0.2.1:319 timestamp=1.000000002 Sync version=2.0 domainNumber=0 sdoId=0/0 sourcePortIdentity=010203.0405.065453/1 sequenceId=7",
		},
		{
			name:   "too short",
			data:   b[:4],
			expect: "01:02:03.456789000 port=319 source=192.0.2.1:319 timestamp=1.000000002 data=0002002c",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := rxMsg{Interface: "eth0", T: tread, Timestamp: 1_000_000_002, Port: 319, Source: "192.0.2.1:319"}
			m.decode(tc.data)
			if got := m.String(); got != tc.expect {
				t.Errorf("got  %s\nwant %s", got, tc.expect)
			}
		})
	}
}
