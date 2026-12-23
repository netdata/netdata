// SPDX-License-Identifier: GPL-3.0-or-later

package tengine

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics [len(reqstatFields)]metrix.SnapshotCounter

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	var metrics collectorMetrics
	for i, name := range reqstatFields {
		metrics[i] = meter.Counter(name)
	}
	return metrics
}

func (m *collectorMetrics) observe(totals *reqstatTotals) {
	for i, counter := range m {
		counter.ObserveTotal(float64(totals[i]))
	}
}
