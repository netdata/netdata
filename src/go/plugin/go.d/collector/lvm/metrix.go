// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || netbsd

package lvm

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// newPoolGauge creates the instrument of one thin pool. Its fields are in the order that writePoolUsage writes them.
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
