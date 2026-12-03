// SPDX-License-Identifier: GPL-3.0-or-later

package fd

import (
	"math"

	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/fd"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
)

type pidOutput = pidtracker.Output[pidshm.FDRow]
type pidTracker = pidtracker.Tracker[native.Snapshot, pidshm.FDRow]

func newPIDTracker(output pidOutput, sources pidtracker.Sources, reportErrors bool) *pidTracker {
	return pidtracker.New(output, sources, native.PIDClose, countPIDEvent, func(row pidtracker.Row[native.Snapshot]) pidshm.FDRow {
		return fdRow(row, reportErrors)
	})
}

func countPIDEvent(counts *native.Snapshot, event native.PIDEvent) {
	switch event.Action {
	case native.PIDOpen:
		counts.Open++
		if event.Error {
			counts.OpenErrors++
		}
	case native.PIDClose:
		counts.Close++
		if event.Error {
			counts.CloseErrors++
		}
	}
}

func newPIDMapTracker(reader native.PIDMapReader, output pidOutput, sources pidtracker.Sources, reportErrors bool) pidtracker.Collection {
	// FD rows carry interval deltas. The per-process origin is only needed by
	// modules whose v6 rows carry cumulative counters.
	return pidtracker.NewMap(reader, output, sources, func(sample pidtracker.Row[native.Snapshot], _ native.Snapshot) pidshm.FDRow {
		return fdRow(sample, reportErrors)
	}, pidtracker.ChangedMapRows)
}

func fdRow(row pidtracker.Row[native.Snapshot], reportErrors bool) pidshm.FDRow {
	result := pidshm.FDRow{
		PID:   row.PID,
		Start: row.Start,
		Comm:  row.Comm,
		CT:    row.CT,
		Open:  pidIntervalCount(row.Current.Open, row.Previous.Open),
		Close: pidIntervalCount(row.Current.Close, row.Previous.Close),
	}
	if reportErrors {
		result.OpenErrors = pidIntervalCount(row.Current.OpenErrors, row.Previous.OpenErrors)
		result.CloseErrors = pidIntervalCount(row.Current.CloseErrors, row.Previous.CloseErrors)
	}
	return result
}

// The v6 wire row carries uint32 interval deltas. Clamp excess activity so
// a large interval cannot masquerade as an interval with few or no calls.
func pidIntervalCount(current, previous uint64) uint32 {
	return uint32(min(current-previous, math.MaxUint32))
}
