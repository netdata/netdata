// SPDX-License-Identifier: GPL-3.0-or-later

package activemq

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics struct {
	meter metrix.SnapshotMeter

	enqueued    metrix.SnapshotCounter
	dequeued    metrix.SnapshotCounter
	unprocessed metrix.SnapshotGauge
	consumers   metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		meter:       meter,
		enqueued:    meter.Counter("enqueued"),
		dequeued:    meter.Counter("dequeued"),
		unprocessed: meter.Gauge("unprocessed"),
		consumers:   meter.Gauge("consumers"),
	}
}

// destinationLabels returns the labels that identify the charts of a destination.
func (m *collectorMetrics) destinationLabels(kind, name string) metrix.LabelSet {
	return m.meter.LabelSet(
		metrix.Label{
			Key:   "destination_type",
			Value: kind,
		},
		metrix.Label{
			Key:   "destination_name",
			Value: name,
		},
	)
}

func (m *collectorMetrics) write(group *destinationGroup) {
	for _, dest := range group.tracked {
		stats := dest.stats
		m.enqueued.ObserveTotal(float64(stats.EnqueueCount), dest.labels)
		m.dequeued.ObserveTotal(float64(stats.DequeueCount), dest.labels)
		m.unprocessed.Observe(float64(stats.EnqueueCount-stats.DequeueCount), dest.labels)
		m.consumers.Observe(float64(stats.ConsumerCount), dest.labels)
	}
}
