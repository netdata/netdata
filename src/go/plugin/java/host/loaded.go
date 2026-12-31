// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"cmp"
	"context"
	"slices"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

// LoadedJVM is a running JVM that has or may have the agent.
type LoadedJVM struct {
	PID int
	// Application and Owner are the ones of the Function.
	Application string
	Owner       string
}

// LoadedJVMs lists the running JVMs that need a restart to unload the agent. It needs
// neither a job nor the receiver.
func LoadedJVMs(ctx context.Context) ([]LoadedJVM, error) {
	return loadedJVMs(ctx, procfs.Root, marker.Dir)
}

func loadedJVMs(ctx context.Context, procDir, markerDir string) ([]LoadedJVM, error) {
	listed, err := jvm.List(ctx, procDir)
	if err != nil {
		return nil, err
	}
	marked, err := marker.Living(procDir, markerDir)
	if err != nil {
		return nil, err
	}
	var loaded []LoadedJVM
	for _, p := range listed {
		i := slices.Index(marked, p.ID)
		if i >= 0 {
			marked = slices.Delete(marked, i, i+1)
		} else if !jvm.ReadAgent(procDir, p.PID).Running {
			continue
		}
		loaded = append(loaded, LoadedJVM{
			PID:         p.PID,
			Application: applicationName(p),
			Owner:       ownerName(p),
		})
	}
	// The others are not recognized as JVMs any more.
	for _, id := range marked {
		loaded = append(loaded, LoadedJVM{
			PID:         id.PID,
			Application: unnamedApplication,
		})
	}
	slices.SortFunc(loaded, func(a, b LoadedJVM) int { return cmp.Compare(a.PID, b.PID) })
	return loaded, nil
}
