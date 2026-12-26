// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"context"
	"errors"
	"io"
	"os"
	"sort"
	"strconv"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func discover(ctx context.Context, root, history string) (protocol.Discovery, error) {
	out := protocol.Discovery{Version: protocol.DiscoveryVersion, Processes: []protocol.Process{}}
	boot, err := procfs.BootID(root)
	if err != nil {
		return out, err
	}
	dir, err := os.Open(root)
	if err != nil {
		return out, err
	}
	defer dir.Close()
	// Stream procfs in batches: only Java rows count towards the response,
	// but unrelated processes can greatly outnumber those rows.
	for {
		entries, err := dir.ReadDir(256)
		if err == io.EOF {
			break
		}
		if err != nil {
			return out, err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return protocol.Discovery{}, err
			}
			pid, err := strconv.Atoi(entry.Name())
			if err != nil || pid <= 0 {
				continue
			}
			p, err := inspect(root, pid, boot)
			if err != nil || p == nil {
				continue
			}
			if len(out.Processes) == protocol.MaxProcesses {
				return protocol.Discovery{}, errors.New("Java discovery response exceeds process limit")
			}
			out.Processes = append(out.Processes, *p)
		}
	}
	markers, err := liveAttempts(ctx, root, history, boot)
	if err != nil {
		return protocol.Discovery{}, err
	}
	for i := range out.Processes {
		p := &out.Processes[i]
		if marker, ok := markers[p.PID]; ok && marker.StartTime == p.StartTime {
			p.PriorLoad = true
			delete(markers, p.PID)
		}
	}
	if len(out.Processes)+len(markers) > protocol.MaxProcesses {
		return protocol.Discovery{}, errors.New("Java discovery response exceeds process limit")
	}
	for _, marker := range markers {
		out.Processes = append(out.Processes, marker)
	}
	sort.Slice(out.Processes, func(i, j int) bool { return out.Processes[i].PID < out.Processes[j].PID })
	return out, nil
}
