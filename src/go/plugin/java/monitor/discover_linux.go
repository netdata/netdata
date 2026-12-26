// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strconv"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// Unrelated processes can greatly outnumber JVMs, so procfs is read in batches.
const procfsBatch = 256

var errTooManyProcesses = errors.New("Java discovery response exceeds process limit")

// discover reports every JVM together with the evidence of prior loads.
func discover(ctx context.Context, procRoot, markersDir string) (protocol.Discovery, error) {
	boot, err := procfs.BootID(procRoot)
	if err != nil {
		return protocol.Discovery{}, err
	}
	processes, err := scan(ctx, procRoot, boot)
	if err != nil {
		return protocol.Discovery{}, err
	}
	markers, err := liveMarkers(ctx, procRoot, markersDir, boot)
	if err != nil {
		return protocol.Discovery{}, err
	}
	processes = mergeMarkers(processes, markers)
	if len(processes) > protocol.MaxProcesses {
		return protocol.Discovery{}, errTooManyProcesses
	}
	slices.SortFunc(processes, func(a, b protocol.Process) int { return cmp.Compare(a.PID, b.PID) })
	return protocol.Discovery{Version: protocol.DiscoveryVersion, Processes: processes}, nil
}

// scan skips processes that cannot be inspected. They may have exited meanwhile.
func scan(ctx context.Context, procRoot, boot string) ([]protocol.Process, error) {
	dir, err := os.Open(procRoot)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	processes := []protocol.Process{}
	for {
		entries, err := dir.ReadDir(procfsBatch)
		if err == io.EOF {
			return processes, nil
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			pid, err := strconv.Atoi(entry.Name())
			if err != nil || pid <= 0 {
				continue
			}
			p, err := inspect(procRoot, pid, boot)
			if err != nil || p == nil {
				continue
			}
			if len(processes) == protocol.MaxProcesses {
				return nil, errTooManyProcesses
			}
			processes = append(processes, *p)
		}
	}
}

// mergeMarkers flags the marked processes and appends the markers that match none of them.
func mergeMarkers(processes []protocol.Process, markers map[int]protocol.Process) []protocol.Process {
	for i := range processes {
		p := &processes[i]
		if marker, ok := markers[p.PID]; ok && marker.StartTime == p.StartTime {
			p.PriorLoad = true
			delete(markers, p.PID)
		}
	}
	for _, marker := range markers {
		processes = append(processes, marker)
	}
	return processes
}
