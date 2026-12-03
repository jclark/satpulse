package main

import (
	"github.com/jclark/satpulse/internal/sdpcmd"
	"github.com/jclark/satpulse/time/app/ptpcmd"
)

func init() {
	commands["sdp"] = sdpcmd.Cmd
	commands["ptp"] = ptpcmd.Cmd
}
