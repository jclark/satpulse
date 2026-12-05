//go:build linux

package sockts

import (
	"encoding/binary"
	"reflect"
	"testing"
	"unsafe"

	"github.com/jclark/satpulse/gps/ptime"
	"golang.org/x/sys/unix"
)

func buildCmsg(level, typ int32, data []byte) []byte {
	buf := make([]byte, unix.CmsgSpace(len(data)))
	hdr := (*unix.Cmsghdr)(unsafe.Pointer(&buf[0]))
	hdr.Level = level
	hdr.Type = typ
	hdr.SetLen(unix.CmsgLen(len(data)))
	copy(buf[unix.CmsgLen(0):], data)
	return buf
}

// timestampingCmsg returns an SO_TIMESTAMPING_NEW control message with the
// software timestamp ts[0] set to swSec and the raw hardware timestamp ts[2]
// set to hwSec, hwNsec.
func timestampingCmsg(swSec, hwSec, hwNsec int64) []byte {
	payload := make([]byte, scmTimestamping64Size)
	binary.NativeEndian.PutUint64(payload[0:8], uint64(swSec))
	binary.NativeEndian.PutUint64(payload[32:40], uint64(hwSec))
	binary.NativeEndian.PutUint64(payload[40:48], uint64(hwNsec))
	return buildCmsg(unix.SOL_SOCKET, unix.SO_TIMESTAMPING_NEW, payload)
}

func TestParseRxTimestamp(t *testing.T) {
	type result struct {
		TS ptime.Time
		OK bool
	}
	tests := []struct {
		name      string
		oob       []byte
		expect    result
		expectErr bool
	}{
		{
			name:   "raw hardware timestamp",
			oob:    timestampingCmsg(0, 1796100123, 456789012),
			expect: result{ptime.Time(1796100123*1_000_000_000 + 456789012), true},
		},
		{
			name:   "software timestamp only",
			oob:    timestampingCmsg(1796100123, 0, 0),
			expect: result{0, false},
		},
		{
			name:   "no control message",
			oob:    nil,
			expect: result{0, false},
		},
		{
			name:      "raw hardware timestamp past 2262",
			oob:       timestampingCmsg(0, 9223372037, 0),
			expectErr: true,
		},
		{
			name:      "short payload",
			oob:       buildCmsg(unix.SOL_SOCKET, unix.SO_TIMESTAMPING_NEW, make([]byte, 16)),
			expectErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, ok, err := parseRxTimestamp(tc.oob)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := (result{ts, ok}); !reflect.DeepEqual(got, tc.expect) {
				t.Errorf("got  %+v\nwant %+v", got, tc.expect)
			}
		})
	}
}

func TestParseErrQueue(t *testing.T) {
	type result struct {
		TS    ptime.Time
		HasTS bool
		EE    unix.SockExtendedErr
		HasEE bool
	}
	ee := unix.SockExtendedErr{Errno: uint32(unix.ENOMSG), Origin: unix.SO_EE_ORIGIN_TIMESTAMPING, Data: 42}
	eePayload := make([]byte, 16)
	binary.NativeEndian.PutUint32(eePayload[0:4], ee.Errno)
	eePayload[4] = ee.Origin
	binary.NativeEndian.PutUint32(eePayload[12:16], ee.Data)
	eeCmsg := buildCmsg(unix.SOL_IP, unix.IP_RECVERR, eePayload)
	tests := []struct {
		name   string
		oob    []byte
		expect result
	}{
		{
			name:   "timestamp and extended error",
			oob:    append(timestampingCmsg(0, 1796100999, 100200300), eeCmsg...),
			expect: result{ptime.Time(1796100999*1_000_000_000 + 100200300), true, ee, true},
		},
		{
			name:   "extended error only",
			oob:    eeCmsg,
			expect: result{0, false, ee, true},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, hasTS, ee, hasEE, err := parseErrQueue(tc.oob)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := (result{ts, hasTS, ee, hasEE}); !reflect.DeepEqual(got, tc.expect) {
				t.Errorf("got  %+v\nwant %+v", got, tc.expect)
			}
		})
	}
}

func TestRxFilterAcceptable(t *testing.T) {
	tests := []struct {
		name              string
		requested, actual RxFilter
		expect            bool
	}{
		{"exact", RxFilterPTPv2Event, RxFilterPTPv2Event, true},
		{"all", RxFilterPTPv2Event, RxFilterAll, true},
		{"v2 event for v2 L4 event", RxFilterPTPv2L4Event, RxFilterPTPv2Event, true},
		{"none", RxFilterPTPv2Event, RxFilterNone, false},
	}
	for _, tc := range tests {
		if got := rxFilterAcceptable(tc.requested, tc.actual); got != tc.expect {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.expect)
		}
	}
}

func TestTSInfoNames(t *testing.T) {
	info := TSInfo{
		Timestamping: unix.SOF_TIMESTAMPING_TX_HARDWARE | unix.SOF_TIMESTAMPING_RAW_HARDWARE | 0x40000,
		TxTypes:      1<<unix.HWTSTAMP_TX_OFF | 1<<unix.HWTSTAMP_TX_ON,
		RxFilters:    1<<unix.HWTSTAMP_FILTER_NONE | 1<<unix.HWTSTAMP_FILTER_PTP_V2_L4_EVENT | 1<<20,
	}
	type names struct {
		Timestamping, TxTypes, RxFilters []string
	}
	got := names{
		Timestamping: TimestampingFlagNames(info.Timestamping),
		TxTypes:      stringsOf(info.SupportedTxTypes()),
		RxFilters:    stringsOf(info.SupportedRxFilters()),
	}
	expect := names{
		Timestamping: []string{"TX_HARDWARE", "RAW_HARDWARE", "0x40000"},
		TxTypes:      []string{"OFF", "ON"},
		RxFilters:    []string{"NONE", "PTP_V2_L4_EVENT", "20"},
	}
	if !reflect.DeepEqual(got, expect) {
		t.Errorf("got  %+v\nwant %+v", got, expect)
	}
}

func stringsOf[T interface{ String() string }](vs []T) []string {
	var s []string
	for _, v := range vs {
		s = append(s, v.String())
	}
	return s
}
