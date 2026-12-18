// SPDX-License-Identifier: GPL-3.0-or-later

package typesense

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// healthStates are the dimensions of the health status chart: "ok" and the resource errors of /health in lowercase.
var healthStates = []string{"ok", "out_of_disk", "out_of_memory"}

type metrics struct {
	health metrix.StateSetInstrument
	stats  metrix.SnapshotMeasureSetGauge
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	statsFields := []string{
		"total_requests_per_second",
		"search_requests_per_second",
		"write_requests_per_second",
		"import_requests_per_second",
		"delete_requests_per_second",
		"overloaded_requests_per_second",
		"search_latency_ms",
		"write_latency_ms",
		"import_latency_ms",
		"delete_latency_ms",
	}
	specs := make([]metrix.MeasureFieldSpec, len(statsFields))
	for i, name := range statsFields {
		specs[i].Name = name
	}
	return metrics{
		health: meter.StateSet("health_status",
			metrix.WithStateSetStates(healthStates...),
			metrix.WithStateSetMode(metrix.ModeBitSet),
		),
		stats: meter.MeasureSetGauge("stats", metrix.WithMeasureSetFields(specs...)),
	}
}
