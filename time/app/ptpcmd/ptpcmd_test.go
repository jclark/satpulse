//go:build linux

package ptpcmd

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseFlags(t *testing.T) {
	tests := []struct {
		args      []string
		expect    flagVars
		expectErr string
	}{
		{args: []string{"eth0"}, expect: flagVars{iface: "eth0", minorVersion: -1, timeout: 10 * time.Second}},
		{args: []string{"-l", "--hwtstamp", "-t", "0", "-j", "eth0"}, expect: flagVars{mode: modeListen, iface: "eth0", hwtstamp: true, minorVersion: -1, jsonl: true}},
		{args: []string{"-s", "--ptp-minor-version", "0", "eth0"}, expect: flagVars{mode: modeSync, iface: "eth0", timeout: 10 * time.Second}},
		{args: nil, expectErr: "exactly one argument"},
		{args: []string{"eth0", "eth1"}, expectErr: "exactly one argument"},
		{args: []string{"-l", "-s", "eth0"}, expectErr: "cannot be used together"},
		{args: []string{"--hwtstamp", "eth0"}, expectErr: "requires --listen"},
		{args: []string{"-s", "--hwtstamp", "eth0"}, expectErr: "requires --listen"},
		{args: []string{"-l", "--ptp-minor-version", "0", "eth0"}, expectErr: "requires --sync"},
		{args: []string{"-s", "--ptp-minor-version", "2", "eth0"}, expectErr: "must be 0 or 1"},
		{args: []string{"-t", "5", "eth0"}, expectErr: "requires --listen or --sync"},
		{args: []string{"-l", "-t", "-1", "eth0"}, expectErr: "not be negative"},
		{args: []string{"-l", "-t", "NaN", "eth0"}, expectErr: "must be finite"},
		{args: []string{"-l", "-t", "1e-10", "eth0"}, expectErr: "too small"},
		{args: []string{"-l", "-t", "1e300", "eth0"}, expectErr: "too large"},
	}
	for _, tc := range tests {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			got, _, _, err := parseFlags("ptp", tc.args)
			if tc.expectErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.expectErr) {
					t.Fatalf("error %v, want containing %q", err, tc.expectErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.expect) {
				t.Errorf("got  %+v\nwant %+v", got, tc.expect)
			}
		})
	}
}
