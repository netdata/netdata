// SPDX-License-Identifier: GPL-3.0-or-later

package fd

import (
	"math"

	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/fd"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
)

type pidCounters struct {
	open, close, openErrors, closeErrors uint64
}

type pidOutput = pidtracker.Output[pidshm.FDRow]
type pidTracker = pidtracker.Tracker[native.PIDEvent, pidCounters, pidshm.FDRow]

func newPIDTracker(output pidOutput, sources pidtracker.Sources, reportErrors bool) *pidTracker {
	count := func(counts *pidCounters, event native.PIDEvent) {
		switch event.Action {
		case native.PIDOpen:
			counts.open++
			if reportErrors && event.Error {
				counts.openErrors++
			}
		case native.PIDClose:
			counts.close++
			if reportErrors && event.Error {
				counts.closeErrors++
			}
		}
	}
	return pidtracker.New(output, sources, pidEventKey, count, fdRow)
}

func pidEventKey(event native.PIDEvent) (uint32, uint64) {
	switch event.Action {
	case native.PIDOpen, native.PIDClose:
		return event.TGID, event.Time
	default:
		return 0, 0
	}
}

func fdRow(row pidtracker.Row[pidCounters]) pidshm.FDRow {
	return pidshm.FDRow{
		PID:         row.PID,
		Start:       row.Start,
		Comm:        row.Comm,
		CT:          row.CT,
		Open:        pidIntervalCount(row.Current.open, row.Previous.open),
		Close:       pidIntervalCount(row.Current.close, row.Previous.close),
		OpenErrors:  pidIntervalCount(row.Current.openErrors, row.Previous.openErrors),
		CloseErrors: pidIntervalCount(row.Current.closeErrors, row.Previous.closeErrors),
	}
}

// The v6 wire row carries uint32 interval deltas. Clamp excess activity so
// a large interval cannot masquerade as an interval with few or no calls.
func pidIntervalCount(current, previous uint64) uint32 {
	return uint32(min(current-previous, math.MaxUint32))
}
