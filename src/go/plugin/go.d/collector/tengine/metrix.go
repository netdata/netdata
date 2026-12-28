// SPDX-License-Identifier: GPL-3.0-or-later

package tengine

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// collectorMetrics has an instrument for each of reqstatCounters, in the same order.
type collectorMetrics [len(reqstatCounters)]metrix.SnapshotCounter

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")

	var m collectorMetrics
	for i, name := range reqstatCounters {
		m[i] = meter.Counter(name)
	}
	return m
}

func (m *collectorMetrics) observe(totals *reqstatTotals) {
	for i, total := range totals {
		m[i].ObserveTotal(float64(total))
	}
}
