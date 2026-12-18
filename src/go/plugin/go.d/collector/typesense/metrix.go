// SPDX-License-Identifier: GPL-3.0-or-later

package typesense

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

var healthStates = []string{"ok", "out_of_disk", "out_of_memory"}

type metrics struct {
	health metrix.StateSetInstrument
	stats  metrix.SnapshotMeasureSetGauge
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	fields := []metrix.MeasureFieldSpec{
		{Name: "total_requests_per_second"},
		{Name: "search_requests_per_second"},
		{Name: "write_requests_per_second"},
		{Name: "import_requests_per_second"},
		{Name: "delete_requests_per_second"},
		{Name: "overloaded_requests_per_second"},
		{Name: "search_latency_ms"},
		{Name: "write_latency_ms"},
		{Name: "import_latency_ms"},
		{Name: "delete_latency_ms"},
	}
	return metrics{
		// An unhealthy node without a known resource error has no active state.
		health: meter.StateSet("health_status",
			metrix.WithStateSetStates(healthStates...),
			metrix.WithStateSetMode(metrix.ModeBitSet),
		),
		stats: meter.MeasureSetGauge("stats", metrix.WithMeasureSetFields(fields...)),
	}
}
