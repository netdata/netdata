// SPDX-License-Identifier: GPL-3.0-or-later

package gearman

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type serverMetrics struct {
	jobs     metrix.SnapshotMeasureSetGauge
	priority metrix.SnapshotMeasureSetGauge
}

func newServerMetrics(meter metrix.SnapshotMeter) serverMetrics {
	return serverMetrics{
		jobs:     meter.MeasureSetGauge("jobs", measureFields("running", "waiting")),
		priority: meter.MeasureSetGauge("priority", measureFields("high", "normal", "low")),
	}
}

// functionMetrics has a measure set for each reply, because Gearman can list a function in only one of them.
type functionMetrics struct {
	meter    metrix.SnapshotMeter
	status   metrix.SnapshotMeasureSetGauge
	priority metrix.SnapshotMeasureSetGauge
}

func newFunctionMetrics(meter metrix.SnapshotMeter) functionMetrics {
	return functionMetrics{
		meter: meter,
		status: meter.MeasureSetGauge(
			"function",
			measureFields("jobs_running", "jobs_waiting", "workers_available"),
		),
		priority: meter.MeasureSetGauge("function_priority", measureFields("high", "normal", "low")),
	}
}

func (m *functionMetrics) labels(name string) metrix.LabelSet {
	return m.meter.LabelSet(metrix.Label{
		Key:   "function_name",
		Value: functionLabel(name),
	})
}

func measureFields(names ...string) metrix.InstrumentOption {
	fields := make([]metrix.MeasureFieldSpec, len(names))
	for i, name := range names {
		fields[i].Name = name
	}
	return metrix.WithMeasureSetFields(fields...)
}
