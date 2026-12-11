// SPDX-License-Identifier: GPL-3.0-or-later

package dcstat

import (
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dcstat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
)

func newPIDMapTracker(reader native.PIDMapReader, output pidOutput, sources pidtracker.Sources) pidtracker.Collection {
	return pidtracker.NewMap(reader, output, sources, dcstatMapRow, pidtracker.ChangedMapRows)
}

func dcstatMapRow(row pidtracker.Row[native.LookupCounters], origin native.LookupCounters) pidshm.DCStatRow {
	relative := func(c native.LookupCounters) pidshm.DCStatCounters {
		return pidshm.DCStatCounters{
			Reference: c.Reference - origin.Reference,
			Slow:      c.Slow - origin.Slow,
			Miss:      c.Miss - origin.Miss,
		}
	}
	return pidshm.DCStatRow{
		PID: row.PID, Start: row.Start, Comm: row.Comm, CT: row.CT,
		Current: relative(row.Current), Previous: relative(row.Previous),
	}
}
