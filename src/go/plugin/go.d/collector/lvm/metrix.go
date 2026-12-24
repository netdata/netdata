// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package lvm

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// poolMetrics holds the instruments of one thin pool.
type poolMetrics struct {
	lastState poolState

	state metrix.StateSetInstrument
	usage metrix.SnapshotMeasureSetGauge // data and metadata, in the order that write observes them
}

func newPoolMetrics(store metrix.CollectorStore, id poolID) *poolMetrics {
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
	return &poolMetrics{
		state: meter.StateSet("health_state",
			metrix.WithStateSetMode(metrix.ModeEnum),
			metrix.WithStateSetStates(poolStates...),
		),
		usage: meter.MeasureSetGauge("usage", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "data",
			},
			metrix.MeasureFieldSpec{
				Name: "metadata",
			},
		)),
	}
}
