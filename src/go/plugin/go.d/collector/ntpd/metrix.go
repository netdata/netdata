// SPDX-License-Identifier: GPL-3.0-or-later

package ntpd

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type ntpMetrics struct {
	meter  metrix.SnapshotMeter
	system metrix.SnapshotMeasureSetGauge
	peer   metrix.SnapshotMeasureSetGauge
}

func newNTPMetrics(store metrix.CollectorStore) ntpMetrics {
	meter := store.Write().SnapshotMeter("")
	return ntpMetrics{
		meter:  meter,
		system: newMeasureSet(meter, "system", systemFields),
		peer:   newMeasureSet(meter, "peer", peerFields),
	}
}

func newMeasureSet(meter metrix.SnapshotMeter, name string, fields []string) metrix.SnapshotMeasureSetGauge {
	specs := make([]metrix.MeasureFieldSpec, len(fields))
	for i, field := range fields {
		specs[i].Name = field
	}
	return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...))
}

// writeMetrics writes every value, gaps included: a NaN keeps a discovered peer's charts without repeating an old
// value.
func (c *Collector) writeMetrics(system readings) {
	c.metrics.system.ObservePoint(metrix.MeasureSetPoint{
		Values: system,
	})
	for _, p := range c.peers {
		c.metrics.peer.ObservePoint(metrix.MeasureSetPoint{
			Values: p.values,
		}, p.labels)
	}
}
