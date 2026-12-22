// SPDX-License-Identifier: GPL-3.0-or-later

package phpfpm

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type collectorMetrics struct {
	active    metrix.SnapshotGauge
	maxActive metrix.SnapshotGauge
	idle      metrix.SnapshotGauge
	requests  metrix.SnapshotCounter
	reached   metrix.SnapshotCounter
	slow      metrix.SnapshotCounter
	duration  metrix.SnapshotMeasureSetGauge
	cpu       metrix.SnapshotMeasureSetGauge
	memory    metrix.SnapshotMeasureSetGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	fields := metrix.WithMeasureSetFields(
		metrix.MeasureFieldSpec{Name: "min"},
		metrix.MeasureFieldSpec{Name: "max"},
		metrix.MeasureFieldSpec{Name: "avg"},
	)
	return collectorMetrics{
		active:    meter.Gauge("active_processes"),
		maxActive: meter.Gauge("max_active_processes"),
		idle:      meter.Gauge("idle_processes"),
		requests:  meter.Counter("requests_total"),
		reached:   meter.Counter("max_children_reached_total"),
		slow:      meter.Counter("slow_requests_total"),
		duration:  meter.MeasureSetGauge("request_duration_microseconds", fields),
		cpu:       meter.MeasureSetGauge("request_cpu_percent", fields),
		memory:    meter.MeasureSetGauge("request_memory_bytes", fields),
	}
}

// An empty idle set leaves gaps in the existing charts, even on the first poll.
func (s requestStats) observe(gauge metrix.SnapshotMeasureSetGauge) {
	low, high, avg := math.NaN(), math.NaN(), math.NaN()
	if s.count > 0 {
		low, high, avg = float64(s.min), float64(s.max), float64(s.sum/s.count)
	}
	gauge.ObserveFields(map[string]metrix.SampleValue{
		"min": low,
		"max": high,
		"avg": avg,
	})
}
