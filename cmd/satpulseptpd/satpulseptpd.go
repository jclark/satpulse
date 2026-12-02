//go:build linux

package main

import (
	"os"

	"github.com/jclark/satpulse/time/app/ptpd"
)

func main() {
	ptpd.Cmd(os.Args[0], os.Args[1:])
}
