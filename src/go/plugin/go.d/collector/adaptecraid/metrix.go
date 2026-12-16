// SPDX-License-Identifier: GPL-3.0-or-later

package adaptecraid

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// Snapshot gauge fields can mark both health values unavailable when a device
// is absent. An enum would have to report either ok or critical.
type deviceMetrics struct {
	meter       metrix.SnapshotMeter
	logical     metrix.SnapshotMeasureSetGauge
	physical    metrix.SnapshotMeasureSetGauge
	temperature metrix.SnapshotMeasureSetGauge
}

func newDeviceMetrics(store metrix.CollectorStore) deviceMetrics {
	meter := store.Write().SnapshotMeter("")
	return deviceMetrics{
		meter: meter,
		logical: meter.MeasureSetGauge("logical_device", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "ok",
			},
			metrix.MeasureFieldSpec{
				Name: "critical",
			},
		)),
		physical: meter.MeasureSetGauge("physical_device", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "ok",
			},
			metrix.MeasureFieldSpec{
				Name: "critical",
			},
			metrix.MeasureFieldSpec{
				Name: "smart_warnings",
			},
		)),
		temperature: meter.MeasureSetGauge("physical_device_temperature", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "celsius",
			},
		)),
	}
}
