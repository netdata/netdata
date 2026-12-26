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
	s, err := readJournal(dir)
	if err != nil {
		return nil, err
	}
	if len(s.Attempts) == 0 {
		return nil, nil
	}
	bootID, err := procfs.BootID(procfs.Root)
	if err != nil {
		return nil, err
	}
	if s.BootID != bootID {
		return nil, nil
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
