// SPDX-License-Identifier: GPL-3.0-or-later

package hddtemp

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// sensorStatuses are the fields of the sensor status metric.
var sensorStatuses = []string{
	statusOK,
	statusError,
	statusNotApplicable,
	statusUnknown,
	statusNoSensor,
	statusSleeping,
}

// diskMetrics are measure sets because they can leave a gap for a missing disk or temperature. A state set cannot: it
// would show a missing disk as having none of the statuses.
type diskMetrics struct {
	meter metrix.SnapshotMeter

	temperature  metrix.SnapshotMeasureSetGauge
	sensorStatus metrix.SnapshotMeasureSetGauge
}

func newDiskMetrics(store metrix.CollectorStore) diskMetrics {
	meter := store.Write().SnapshotMeter("")

	measureSet := func(name string, fields ...string) metrix.SnapshotMeasureSetGauge {
		specs := make([]metrix.MeasureFieldSpec, len(fields))
		for i, field := range fields {
			specs[i].Name = field
		}
		return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...))
	}

	return diskMetrics{
		meter:        meter,
		temperature:  measureSet("disk_temperature", "celsius"),
		sensorStatus: measureSet("disk_sensor_status", sensorStatuses...),
	}
}

func (m *diskMetrics) diskLabels(id, model string) metrix.LabelSet {
	return m.meter.LabelSet(
		metrix.Label{
			Key:   "disk_id",
			Value: id,
		},
		metrix.Label{
			Key:   "model",
			Value: model,
		},
	)
}
