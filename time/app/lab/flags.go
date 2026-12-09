package lab

import (
	"fmt"
	"os"

	"github.com/jclark/satpulse/gps/app/cmd"
	"github.com/spf13/pflag"
)

const configFileEnvVar = "SATPULSELAB_CONFIG_FILE"

type flagVars struct {
	verbose     bool
	sdLog       bool
	configFiles []string
}

const summary = `[-h|--help] [-V|--version] [-v|--verbose] [-s|--systemd-log]
       [-f|--config-file path]`

func parseFlags(cmdName string, args []string) (*flagVars, string, error) {
	help := false
	showVersion := false
	vars := flagVars{}

	flags := pflag.NewFlagSet(cmdName, pflag.ContinueOnError)
	flags.BoolVarP(&help, "help", "h", false, "show help")
	flags.BoolVarP(&vars.verbose, "verbose", "v", false, "log more information")
	flags.BoolVarP(&vars.sdLog, "systemd-log", "s", false, "log to stdout with priorities in systemd-compatible format")
	flags.BoolVarP(&showVersion, "version", "V", false, "show version information")
	flags.StringSliceVarP(&vars.configFiles, "config-file", "f", nil, "configuration file")
	usage := func() string {
		return fmt.Sprintf("Usage: %s %s\nOptions:\n%s", cmdName, summary, flags.FlagUsages())
	}
	if err := flags.Parse(args); err != nil {
		return nil, usage(), err
	}
	if help {
		return nil, usage(), nil
	}
	if showVersion {
		return nil, cmd.VersionInfo() + "\n", nil
	}
	if flags.NArg() != 0 {
		return nil, usage(), fmt.Errorf("%s command must not have non-option arguments", cmdName)
	}
	if len(vars.configFiles) == 0 {
		f := os.Getenv(configFileEnvVar)
		if f == "" {
			return nil, "", fmt.Errorf("must specify a config file with -f option or %s environment variable", configFileEnvVar)
		}
		vars.configFiles = []string{f}
	}
	return &vars, "", nil
}
