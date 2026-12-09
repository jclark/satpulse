package main

import (
	"os"

	"github.com/jclark/satpulse/time/app/lab"
)

func main() {
	lab.Cmd(os.Args[0], os.Args[1:])
}
