// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"slices"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

// LoadedPIDs lists the running JVMs that have or may have loaded the agent. It
// needs neither a job nor the receiver.
func LoadedPIDs(ctx context.Context) ([]int, error) {
	return loadedPIDs(ctx, procfs.Root, marker.Dir)
}

func loadedPIDs(ctx context.Context, procDir, markerDir string) ([]int, error) {
	listed, err := jvm.List(ctx, procDir)
	if err != nil {
		return nil, err
	}
	marked, err := marker.Living(procDir, markerDir)
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, id := range marked {
		pids = append(pids, id.PID)
	}
	for _, p := range listed {
		if !slices.Contains(marked, p.ID) && jvm.ReadAgent(procDir, p.PID).Running {
			pids = append(pids, p.PID)
		}
	}
	slices.Sort(pids)
	return pids, nil
}
