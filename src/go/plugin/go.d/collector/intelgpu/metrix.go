// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package intelgpu

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type gpuMetrics struct {
	frequency    metrix.SnapshotGauge
	gpuPower     metrix.SnapshotGauge
	packagePower metrix.SnapshotGauge
	engine       metrix.SnapshotMeasureSetGaugeVec
}

func newGPUMetrics(store metrix.CollectorStore) gpuMetrics {
	meter := store.Write().SnapshotMeter("")
	engineMeter := meter.Vec("engine_instance", "engine_class")

	return gpuMetrics{
		frequency:    meter.Gauge("frequency_actual"),
		gpuPower:     meter.Gauge("power_gpu"),
		packagePower: meter.Gauge("power_package"),
		// A measure set, because a plain gauge cannot represent an engine without a reading.
		engine: engineMeter.MeasureSetGauge("engine", metrix.WithMeasureSetFields(metrix.MeasureFieldSpec{
			Name: "busy",
		})),
	}
}
