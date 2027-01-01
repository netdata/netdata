// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"text/tabwriter"

	"github.com/netdata/netdata/go/plugins/plugin/java/host"
)

const usage = `java.plugin monitors local Java applications for Netdata.

The Netdata Agent starts the plugin and creates one job per application.
A job accepts no data and loads no agent until you change that in the Netdata UI,
in java/java.conf or, for all applications, in java/sd/jvm.conf.

java.plugin [OPTION]
      --status    List the running applications that have or may have the agent
                  of Netdata. It stays until they restart. If they have the
                  launch option of Netdata, remove it before.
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
	loaded, err := host.LoadedJVMs(context.Background())
	if err != nil {
		return err
	}
	return writeStatus(os.Stdout, loaded)
}

func writeStatus(w io.Writer, loaded []host.LoadedJVM) error {
	if len(loaded) == 0 {
		_, err := fmt.Fprintln(w, "No running Java application has the agent of Netdata.")
		return err
	}
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "PID\tAPPLICATION\tOWNER")
	for _, p := range loaded {
		fmt.Fprintf(table, "%d\t%s\t%s\n", p.PID, p.Application, cmp.Or(p.Owner, "unknown"))
	}
	return table.Flush()
}
