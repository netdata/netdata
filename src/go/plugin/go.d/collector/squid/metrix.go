// SPDX-License-Identifier: GPL-3.0-or-later

package squid

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// counterMetrics has a metric for every charted counter, by the name of the counter.
type counterMetrics map[string]metrix.SnapshotCounter

func newCounterMetrics(store metrix.CollectorStore) counterMetrics {
	meter := store.Write().SnapshotMeter("")
	metrics := make(counterMetrics, len(chartedCounters))
	for _, name := range chartedCounters {
		metrics[name] = meter.Counter(name)
	}
	return metrics
}

func (m counterMetrics) observe(counters counterValues) {
	for name, value := range counters {
		m[name].ObserveTotal(value)
	}
}
