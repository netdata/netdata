// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java"
)

const usage = `java.plugin monitors local Java applications for Netdata.

The Netdata Agent starts the plugin. Opt in through Dynamic Configuration or java/java.conf.

java.plugin [OPTION]
      --status    List recorded JVMs that may need a restart to unload monitoring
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

func printStatus(stateDir string) error {
	pids, err := java.ResidualPIDs(stateDir)
	if err != nil {
		return err
	}
	fmt.Printf("Recorded live JVMs that may require restart to unload monitoring: %v\n", pids)
	return nil
}
