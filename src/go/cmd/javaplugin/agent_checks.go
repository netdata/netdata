// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"os"
	"path/filepath"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
)

// startedByCompatibleAgent reports whether the arguments and environment come
// from an Agent that may run the Java job.
func startedByCompatibleAgent(args []string) bool {
	return hasUpdateInterval(args) &&
		agentRestoresSavedJobs() &&
		!agentMonitorsMountedHost() &&
		agentUsesInstalledConfigDir()
}

// The Agent passes its update interval in seconds as the only argument.
func hasUpdateInterval(args []string) bool {
	if len(args) != 2 {
		return false
	}
	seconds, err := strconv.Atoi(args[1])
	return err == nil && seconds > 0
}

// Older Agents cannot resolve saved choices before the file job starts.
func agentRestoresSavedJobs() bool {
	return os.Getenv("NETDATA_DYNCFG_RESTORE") == "1"
}

// Containerized Agents that monitor a mounted host are unsupported.
func agentMonitorsMountedHost() bool {
	return os.Getenv("NETDATA_HOST_PREFIX") != ""
}

// The job belongs to the installed Agent, not to one started with another configuration.
func agentUsesInstalledConfigDir() bool {
	dir := os.Getenv("NETDATA_USER_CONFIG_DIR")
	return dir != "" && filepath.Clean(dir) == buildinfo.UserConfigDir
}
