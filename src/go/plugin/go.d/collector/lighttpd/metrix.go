// SPDX-License-Identifier: GPL-3.0-or-later

package lighttpd

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// Snapshot MeasureSet gauges can report gaps even on the first poll. The template turns the totals into rates.
type metrics struct {
	total      metrix.SnapshotMeasureSetGauge
	servers    metrix.SnapshotMeasureSetGauge
	uptime     metrix.SnapshotMeasureSetGauge
	scoreboard metrix.SnapshotMeasureSetGauge
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	gauge := func(name string, fields ...string) metrix.SnapshotMeasureSetGauge {
		specs := make([]metrix.MeasureFieldSpec, len(fields))
		for i, field := range fields {
			specs[i].Name = field
		}
		return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...))
	}

	states := make([]string, len(scoreboardStates))
	for i, state := range scoreboardStates {
		states[i] = state.name
	}
	return metrics{
		total:      gauge("total", "accesses", "kilobytes"),
		servers:    gauge("servers", "idle", "busy"),
		uptime:     gauge("uptime", "seconds"),
		scoreboard: gauge("scoreboard", states...),
	}
}
