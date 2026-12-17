// SPDX-License-Identifier: GPL-3.0-or-later

package apache

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// workerSlotStates are the characters of the scoreboard and the dimensions that show them.
var workerSlotStates = []struct {
	symbol byte
	name   string
}{
	{'_', "waiting"},
	{'S', "starting"},
	{'R', "reading"},
	{'W', "sending"},
	{'K', "keepalive"},
	{'D', "dns_lookup"},
	{'C', "closing"},
	{'L', "logging"},
	{'G', "finishing"},
	{'I', "idle_cleanup"},
	{'.', "open"},
}

// metrics are snapshot MeasureSet gauges, the instrument that can record an unavailable reading. The totals only grow:
// charts.yaml turns them into rates.
type metrics struct {
	workers          metrix.SnapshotMeasureSetGauge
	scoreboard       metrix.SnapshotMeasureSetGauge
	connections      metrix.SnapshotMeasureSetGauge
	asyncConnections metrix.SnapshotMeasureSetGauge
	total            metrix.SnapshotMeasureSetGauge
	average          metrix.SnapshotMeasureSetGauge
	uptime           metrix.SnapshotMeasureSetGauge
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

	slotStates := make([]string, len(workerSlotStates))
	for i, state := range workerSlotStates {
		slotStates[i] = state.name
	}

	return metrics{
		workers:          gauge("workers", "idle", "busy"),
		scoreboard:       gauge("scoreboard", slotStates...),
		connections:      gauge("connections", "total"),
		asyncConnections: gauge("async_connections", "keepalive", "closing", "writing"),
		total:            gauge("total", "accesses", "kilobytes"),
		average:          gauge("average", "requests_per_second", "bytes_per_second", "bytes_per_request"),
		uptime:           gauge("uptime", "seconds"),
	}
}
