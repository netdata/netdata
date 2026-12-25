// SPDX-License-Identifier: GPL-3.0-or-later

package activemq

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type destinationMetrics struct {
	enqueued, dequeued     metrix.SnapshotCounter
	unprocessed, consumers metrix.SnapshotGauge
}

// Bind once per active destination. A permanent vector would retain departed names.
func newDestinationMetrics(meter metrix.SnapshotMeter, kind, name string) *destinationMetrics {
	meter = meter.WithLabels(
		metrix.Label{Key: "destination_type", Value: kind},
		metrix.Label{Key: "destination_name", Value: destinationLabel(name)},
	)
	return &destinationMetrics{
		enqueued:    meter.Counter("enqueued"),
		dequeued:    meter.Counter("dequeued"),
		unprocessed: meter.Gauge("unprocessed"),
		consumers:   meter.Gauge("consumers"),
	}
}

func (group *destinationGroup) write() {
	for _, d := range group.active {
		s := d.stats
		d.metrics.enqueued.ObserveTotal(float64(s.EnqueueCount))
		d.metrics.dequeued.ObserveTotal(float64(s.DequeueCount))
		d.metrics.unprocessed.Observe(float64(s.EnqueueCount - s.DequeueCount))
		d.metrics.consumers.Observe(float64(s.ConsumerCount))
	}
}
