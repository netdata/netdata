// SPDX-License-Identifier: GPL-3.0-or-later

package riakkv

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// statsMetrics has a function for every charted statistic, by name, that records its value.
type statsMetrics map[string]func(value metrix.SampleValue, labels ...metrix.LabelSet)

func newStatsMetrics(store metrix.CollectorStore) statsMetrics {
	meter := store.Write().SnapshotMeter("")
	metrics := make(statsMetrics, len(counterStats)+len(gaugeStats))
	for _, name := range counterStats {
		metrics[name] = meter.Counter(name).ObserveTotal
	}
	for _, name := range gaugeStats {
		metrics[name] = meter.Gauge(name).Observe
	}
	return metrics
}
