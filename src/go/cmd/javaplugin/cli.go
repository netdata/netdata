// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/java/host"
)

const usage = `java.plugin monitors local Java applications for Netdata.

The Netdata Agent starts the plugin and creates one job per application.
A job accepts no data and loads no agent until you change that in the Netdata UI,
in java/java.conf or, for all applications, in java/sd/jvm.conf.

java.plugin [OPTION]
      --status    List running JVMs that need a restart to unload monitoring.
                  Remove the launch option of Netdata before, if they have it.
  -v, --version   Show the Netdata version
  -h, --help      Show this help`

type command int

const (
	commandRun command = iota
	commandStatus
	commandVersion
	commandHelp
)

// parseCommand accepts a closed list of options instead of using cli.Parse.
// Its -m, -c and -d would let the plugin instrument JVMs outside the Agent.
// Any other arguments select commandRun, which only a compatible Agent can start.
func parseCommand(args []string) command {
	if len(args) != 2 {
		return commandRun
	}
	switch args[1] {
	case "--status":
		return commandStatus
	case "-v", "--version":
		return commandVersion
	case "-h", "--help":
		return commandHelp
	default:
		return commandRun
	}
}

func printStatus() error {
	pids, err := host.LoadedPIDs(context.Background())
	if err != nil {
		return err
	}
	fmt.Printf("Running JVMs that need a restart to unload monitoring: %v\n", pids)
	return nil
}
