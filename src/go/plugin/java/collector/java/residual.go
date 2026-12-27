// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"slices"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

// ResidualPIDs lists running JVMs that have or may have loaded the agent. It is
// available after withdrawal, without acquiring the job, binding the port,
// running discovery, or opening an Attach connection.
func ResidualPIDs(dir string) ([]int, error) {
	bootID, err := procfs.BootID(procfs.Root)
	if err != nil {
		return nil, err
	}
	s, err := readJournal(dir, bootID)
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, a := range s.Attempts {
		if a.mayBeLoaded() && !processGone(procfs.Root, a.Process) {
			pids = append(pids, a.Process.PID)
		}
	}
	slices.Sort(pids)
	return pids, nil
}
