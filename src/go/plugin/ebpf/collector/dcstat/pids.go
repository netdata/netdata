// SPDX-License-Identifier: GPL-3.0-or-later

package dcstat

import (
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dcstat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
)

type pidOutput = pidtracker.Output[pidshm.DCStatRow]
type pidTracker = pidtracker.Tracker[native.PIDEvent, pidshm.DCStatCounters, pidshm.DCStatRow]

func newPIDTracker(output pidOutput, sources pidtracker.Sources) *pidTracker {
	return pidtracker.New(output, sources, pidEventKey, countPIDEvent, dcstatRow)
}

func pidEventKey(event native.PIDEvent) (uint32, uint64) {
	if event.Action > native.PIDSlowMiss {
		return 0, 0
	}
	return event.TGID, event.Time
}

func countPIDEvent(counts *pidshm.DCStatCounters, event native.PIDEvent) {
	switch event.Action {
	case native.PIDReference:
		counts.Reference++
	case native.PIDSlow:
		counts.Slow++
	case native.PIDSlowMiss:
		counts.Slow++
		counts.Miss++
	}
}

func dcstatRow(row pidtracker.Row[pidshm.DCStatCounters]) pidshm.DCStatRow {
	return pidshm.DCStatRow{
		PID:      row.PID,
		Start:    row.Start,
		Comm:     row.Comm,
		CT:       row.CT,
		Current:  row.Current,
		Previous: row.Previous,
	}
}
