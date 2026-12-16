// SPDX-License-Identifier: GPL-3.0-or-later

package intelgpu

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type gpuMetrics struct {
	frequency    metrix.SnapshotGauge
	gpuPower     metrix.SnapshotGauge
	packagePower metrix.SnapshotGauge
	engineBusy   metrix.SnapshotMeasureSetGaugeVec
	engines      map[string]metrix.SnapshotMeasureSetGauge
}

func newGPUMetrics(store metrix.CollectorStore) gpuMetrics {
	meter := store.Write().SnapshotMeter("")
	engine := meter.Vec("engine_instance", "engine_class")
	return gpuMetrics{
		frequency:    meter.Gauge("frequency_actual"),
		gpuPower:     meter.Gauge("power_gpu"),
		packagePower: meter.Gauge("power_package"),
		engineBusy: engine.MeasureSetGauge("engine", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "busy",
			},
		)),
		engines: make(map[string]metrix.SnapshotMeasureSetGauge),
	}
}

func (m *gpuMetrics) observe(stats *gpuSummaryStats) {
	m.frequency.Observe(hundredths(stats.Frequency.Actual))
	m.gpuPower.Observe(hundredths(stats.Power.GPU))
	m.packagePower.Observe(hundredths(stats.Power.Package))

	// A missing engine keeps its chart with a gap. Zero means the engine was idle.
	point := metrix.MeasureSetPoint{
		Values: make([]float64, 1),
	}
	for name, busy := range m.engines {
		point.Values[0] = math.NaN()
		if engine, ok := stats.Engines[name]; ok {
			point.Values[0] = hundredths(engine.Busy)
		}
		busy.ObservePoint(point)
	}
}

func hundredths(value float64) float64 {
	return float64(int64(value * 100))
}
