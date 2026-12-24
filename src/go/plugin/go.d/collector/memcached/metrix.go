// SPDX-License-Identifier: GPL-3.0-or-later

package memcached

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type serverMetrics struct {
	gauges         map[string]metrix.SnapshotGauge   // by statistic
	counters       map[string]metrix.SnapshotCounter // by statistic
	availableBytes metrix.SnapshotGauge
}

// newServerMetrics creates a metric for each charted statistic, with the same name.
func newServerMetrics(store metrix.CollectorStore) *serverMetrics {
	meter := store.Write().SnapshotMeter("")

	m := &serverMetrics{
		gauges:         make(map[string]metrix.SnapshotGauge, len(chartedGauges)),
		counters:       make(map[string]metrix.SnapshotCounter, len(chartedCounters)),
		availableBytes: meter.Gauge("available_bytes"),
	}
	for _, name := range chartedGauges {
		m.gauges[name] = meter.Gauge(name)
	}
	for _, name := range chartedCounters {
		m.counters[name] = meter.Counter(name)
	}
	return m
}

// observe skips the statistics that Memcached did not report.
func (m *serverMetrics) observe(stats serverStats) {
	for name, gauge := range m.gauges {
		if v, ok := stats[name]; ok {
			gauge.Observe(float64(v))
		}
	}
	for name, counter := range m.counters {
		if v, ok := stats[name]; ok {
			counter.ObserveTotal(float64(v))
		}
	}
	if v, ok := stats.availableBytes(); ok {
		m.availableBytes.Observe(float64(v))
	}
}
