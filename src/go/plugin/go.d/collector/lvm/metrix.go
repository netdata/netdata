// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || netbsd

package lvm

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

func newPoolGauge(store metrix.CollectorStore, id poolID) metrix.SnapshotMeasureSetGauge {
	meter := store.Write().SnapshotMeter(id.metricPrefix()).WithLabels(
		metrix.Label{
			Key:   "vg_name",
			Value: id.vg,
		},
		metrix.Label{
			Key:   "lv_name",
			Value: id.lv,
		},
		metrix.Label{
			Key:   "volume_type",
			Value: "thin_pool",
		},
	)
	return meter.MeasureSetGauge("usage", metrix.WithMeasureSetFields(
		metrix.MeasureFieldSpec{
			Name: "data",
		},
		metrix.MeasureFieldSpec{
			Name: "metadata",
		},
	))
}

func (c *Collector) writeUsage(pools map[poolID]poolUsage) {
	// As in V1, a pool keeps its charts for the life of the job. A missing pool
	// gets gaps on both charts, even when it was seen only during Check.
	for id, gauge := range c.pools {
		usage, ok := pools[id]
		if !ok {
			usage = unavailableUsage()
		}
		gauge.ObservePoint(metrix.MeasureSetPoint{
			Values: []metrix.SampleValue{usage.data, usage.metadata},
		})
	}
}
