//go:build linux

package ptpcmd

import (
	"fmt"
	"strings"

	"github.com/jclark/satpulse/time/lib/sockts"
)

// ifaceInfo describes the timestamping of an interface.
type ifaceInfo struct {
	Interface    string   `json:"interface"`
	PHC          string   `json:"phc,omitempty"`
	Timestamping []string `json:"timestamping"`
	TxTypes      []string `json:"txTypes"`
	RxFilters    []string `json:"rxFilters"`
	TxType       string   `json:"txType,omitempty"`
	RxFilter     string   `json:"rxFilter,omitempty"`
}

// describe shows the timestamping capabilities and current configuration of
// ifname. A driver that cannot report its configuration without changing it
// gives no current configuration.
func describe(ifname string, out printer) error {
	ts, err := sockts.ReadTSInfo(ifname)
	if err != nil {
		return err
	}
	info := ifaceInfo{
		Interface:    ifname,
		Timestamping: sockts.TimestampingFlagNames(ts.Timestamping),
		TxTypes:      names(ts.SupportedTxTypes()),
		RxFilters:    names(ts.SupportedRxFilters()),
	}
	if ts.PHCIndex >= 0 {
		info.PHC = fmt.Sprintf("/dev/ptp%d", ts.PHCIndex)
	}
	if tx, rx, err := sockts.ReadHW(ifname); err == nil {
		info.TxType, info.RxFilter = tx.String(), rx.String()
	}
	return out.print(info)
}

func names[T fmt.Stringer](vs []T) []string {
	s := make([]string, len(vs))
	for i, v := range vs {
		s[i] = v.String()
	}
	return s
}

func (info ifaceInfo) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "interface: %s\n", info.Interface)
	if info.PHC != "" {
		fmt.Fprintf(&b, "phc: %s\n", info.PHC)
	}
	fmt.Fprintf(&b, "timestamping: %s\n", joinNames(info.Timestamping))
	fmt.Fprintf(&b, "tx types: %s\n", joinNames(info.TxTypes))
	fmt.Fprintf(&b, "rx filters: %s\n", joinNames(info.RxFilters))
	if info.TxType != "" {
		fmt.Fprintf(&b, "current tx type: %s\n", info.TxType)
		fmt.Fprintf(&b, "current rx filter: %s\n", info.RxFilter)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func joinNames(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, " ")
}
