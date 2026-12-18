//go:build linux

package phc

import (
	"reflect"
	"testing"
	"unsafe"

	"github.com/jclark/satpulse/gps/ptime"
	"golang.org/x/sys/unix"
)

// TestReadExttsTime checks that ReadExtts reconstructs the full int64 seconds
// of an external-timestamp event. On 32-bit builds an intermediate int32
// conversion truncated any time past 2038-01-19 (math.MaxInt32 seconds),
// silently corrupting every PPS/external timestamp from then on.
func TestReadExttsTime(t *testing.T) {
	type result struct {
		Time  ptime.Time
		Index uint32
	}
	tests := []struct {
		name   string
		sec    int64
		nsec   uint32
		index  uint32
		expect result
	}{
		{
			name:   "pre-2038",
			sec:    1735730167, // 2025-01-01
			nsec:   250000000,
			index:  1,
			expect: result{ptime.Unix(1735730167, 250000000), 1},
		},
		{
			name:   "post-2038",
			sec:    int64(1)<<31 + 5, // 2147483653, just past the int32 seconds limit
			nsec:   123456789,
			index:  2,
			expect: result{ptime.Unix(int64(1)<<31+5, 123456789), 2},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			event := unix.PtpExttsEvent{
				T:     unix.PtpClockTime{Sec: tc.sec, Nsec: tc.nsec},
				Index: tc.index,
			}
			fds := make([]int, 2)
			if err := unix.Pipe(fds); err != nil {
				t.Fatalf("pipe: %v", err)
			}
			defer unix.Close(fds[0])
			defer unix.Close(fds[1])
			buf := unsafe.Slice((*byte)(unsafe.Pointer(&event)), int(unsafe.Sizeof(event)))
			if _, err := unix.Write(fds[1], buf); err != nil {
				t.Fatalf("write: %v", err)
			}
			clk := &Clock{fd: fds[0]}
			gotTime, gotIndex, err := clk.ReadExtts()
			if err != nil {
				t.Fatalf("ReadExtts: %v", err)
			}
			got := result{gotTime, gotIndex}
			if !reflect.DeepEqual(got, tc.expect) {
				t.Errorf("got  %+v (%v)\nwant %+v (%v)", got, gotTime, tc.expect, tc.expect.Time)
			}
		})
	}
}

// TestExttsMaskSingle checks that the ENOTTY a kernel gives for the mask
// ioctls on a file that does not support them, as before Linux 6.7,
// is not treated as an error.
func TestExttsMaskSingle(t *testing.T) {
	fds := make([]int, 2)
	if err := unix.Pipe(fds); err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer unix.Close(fds[0])
	defer unix.Close(fds[1])
	clk := &Clock{fd: fds[0]}
	if err := clk.ExttsMaskSingle(0); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if err := clk.ExttsMask([]uint32{0, 1, 2}); err != nil {
		t.Errorf("unexpected error from ExttsMask: %v", err)
	}
}

func TestReadExttsSubnano(t *testing.T) {
	fds := make([]int, 2)
	if err := unix.Pipe(fds); err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fds[0])
	defer unix.Close(fds[1])
	clk := &Clock{fd: fds[0]}
	for _, tc := range []struct {
		word uint32
		want float64
	}{
		{0, 0}, {1, 0x1p-32}, {0x20000000, 0.125},
		{0x80000000, -0.5}, {0xa0000000, -0.375}, {0xffffffff, -0x1p-32},
	} {
		ev := unix.PtpExttsEvent{T: unix.PtpClockTime{Sec: 2, Reserved: tc.word}, Index: 7}
		buf := unsafe.Slice((*byte)(unsafe.Pointer(&ev)), int(unsafe.Sizeof(ev)))
		if _, err := unix.Write(fds[1], buf); err != nil {
			t.Fatal(err)
		}
		ts, idx, err := clk.ReadExttsSubnano()
		if err != nil || idx != 7 || ts.Nano != 2e9 || ts.NanoFrac != tc.want {
			t.Errorf("%08x: got %#v, %d, %v", tc.word, ts, idx, err)
		}
	}
}

func TestEnableExttsSubnano(t *testing.T) {
	const rising = unix.PTP_ENABLE_FEATURE | unix.PTP_RISING_EDGE
	const both = rising | unix.PTP_FALLING_EDGE
	const frac = 1 << 5
	for _, tc := range []struct {
		name    string
		errors  []error
		flags   []uint32
		edges   int
		subnano bool
		err     error
	}{
		{"rising", nil, []uint32{rising | frac}, 1, true, nil},
		{"both", []error{unix.EOPNOTSUPP}, []uint32{rising | frac, both | frac}, 2, true, nil},
		{"stock kernel", []error{unix.EINVAL}, []uint32{rising | frac, rising}, 1, false, nil},
		{"stock driver", []error{unix.EOPNOTSUPP, unix.EOPNOTSUPP}, []uint32{rising | frac, both | frac, rising}, 1, false, nil},
		{"no REQUEST2", []error{unix.ENOTTY}, []uint32{rising | frac, unix.PTP_ENABLE_FEATURE}, 0, false, nil},
		{"legacy", []error{unix.EINVAL, unix.EOPNOTSUPP, unix.EOPNOTSUPP}, []uint32{rising | frac, rising, both, unix.PTP_ENABLE_FEATURE}, 0, false, nil},
		{"fatal", []error{unix.EIO}, []uint32{rising | frac}, 0, false, unix.EIO},
		{"fallback fails", []error{unix.EINVAL, unix.EBUSY}, []uint32{rising | frac, rising}, 0, false, unix.EBUSY},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var flags []uint32
			edges, subnano, err := enableExttsSubnano(7, func(req *unix.PtpExttsRequest) error {
				if req.Index != 7 {
					t.Fatalf("index %d", req.Index)
				}
				flags = append(flags, req.Flags)
				if len(flags) <= len(tc.errors) {
					return tc.errors[len(flags)-1]
				}
				return nil
			})
			if !reflect.DeepEqual(flags, tc.flags) || edges != tc.edges || subnano != tc.subnano || err != tc.err {
				t.Errorf("flags %v, edges %d, subnano %t, err %v", flags, edges, subnano, err)
			}
		})
	}
}
