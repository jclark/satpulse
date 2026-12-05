//go:build linux

package phc

import (
	"bytes"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)


const cm4Flags DriverFlags = DriverKnown | DriverOneEdge | DriverPoll4Hz | DriverCarrier | DriverNoPTPv21 | DriverSlowTxTS
const intelFlags DriverFlags = DriverKnown | DriverBothEdges

// The TI am65-cpts PHC timestamps only the rising edge, but the driver does not set
// supported_extts_flags, so PTP_EXTTS_REQUEST2 rejects any edge flags and ExttsEnable
// cannot discover the edge count; it has to come from here.
const am65Flags DriverFlags = DriverKnown | DriverOneEdge

// stmmac (ethtool driver name st_gmac for GMAC and GMAC4 cores, st_xgmac for XGMAC cores)
// has the same problem:
// the auxiliary snapshot inputs timestamp only the rising edge, but the driver does not set
// supported_extts_flags.
const stmmacFlags DriverFlags = DriverKnown | DriverOneEdge

func IfDriverFlags(ifname string) (DriverFlags, error) {
	name, err := IfDriverName(ifname)
	if err != nil {
		return 0, err
	}
	flags, lookAtPhy := IfDriverNameFlags(name)
	if flags != 0 || !lookAtPhy {
		return flags, nil
	}
	id, err := IfPhyID(ifname)
	if err != nil {
		return 0, err
	}
	return PhyIDDriverFlags(id), nil
}

// IfDriverNameFlags returns the driver flags for the given driver name.
// The second return value is true if we should look at the PHY ID to get the flags.
func IfDriverNameFlags(driverName string) (DriverFlags, bool) {
	switch driverName {
	case "igb", "igc":
		return intelFlags, false
	case "am65-cpsw-nuss":
		return am65Flags, false
	case "st_gmac", "st_xgmac":
		return stmmacFlags, false
	case "bcmgenet", "macb":
		return 0, true
	default:
		return 0, false
	}
}

func IfDriverName(ifname string) (name string, err error) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	if err != nil {
		return "", fmt.Errorf("could not create a socket: %w", err)
	}
	defer func() {
		err2 := unix.Close(fd)
		if err == nil {
			err = err2
		}
	}()
	drvInfo, err := unix.IoctlGetEthtoolDrvinfo(fd, ifname)
	if err != nil {
		err = fmt.Errorf("ETHTOOL_GDRVINFO %s: %w", ifname, err)
		return
	}
	s := drvInfo.Driver[:]
	i := bytes.IndexByte(s, 0)
	if i >= 0 {
		s = s[:i]
	}
	name = string(s)
	return
}


func IfPhyID(ifname string) (PhyID, error) {
	path := fmt.Sprintf("/sys/class/net/%s/phydev/phy_id", ifname)
	data, err := os.ReadFile(path)
	if err != nil {
		// it's not really an error for the file not to exist
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	id, err := parsePhyID(string(data))
	if err != nil {
		return 0, fmt.Errorf("could not parse %s: %w", path, err)
	}
	return id, nil
}

const phyBCM54210E PhyID = 0x600d84a0
const bcmPhyIDMask PhyID = 0xFFFFFFF0

func PhyIDDriverFlags(id PhyID) DriverFlags {
	if id&bcmPhyIDMask == phyBCM54210E {
		return cm4Flags
	}
	return 0
}

func parsePhyID(s string) (PhyID, error) {
	var id uint32
	n, err := fmt.Sscanf(s, "0x%x\n", &id)
	if err != nil {
		return 0, err
	}
	if n != 1 {
		return 0, errors.New("expected hexadecimal number")
	}
	return PhyID(id), nil
}
