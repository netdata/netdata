// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package w1sensor

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type sensorMetrics struct {
	meter metrix.SnapshotMeter

	// A measure set can leave a gap for a missing sensor, a plain gauge cannot.
	temperature metrix.SnapshotMeasureSetGauge
}

func newSensorMetrics(store metrix.CollectorStore) sensorMetrics {
	meter := store.Write().SnapshotMeter("")
	return sensorMetrics{
		meter: meter,
		temperature: meter.MeasureSetGauge("sensor", metrix.WithMeasureSetFields(metrix.MeasureFieldSpec{
			Name: "temperature",
		})),
	}
}

func (m *sensorMetrics) sensorLabels(id string) metrix.LabelSet {
	return m.meter.LabelSet(
		metrix.Label{
			Key:   "sensor_id",
			Value: id,
		},
		metrix.Label{
			Key:   "dimension",
			Value: "w1sensor_" + id + "_temperature",
		},
	)
}
