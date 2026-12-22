// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package nvidia_smi

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// performanceStates are the P-states of NVIDIA GPUs, from maximum (P0) to minimum (P15) performance.
var performanceStates = []string{
	"P0", "P1", "P2", "P3", "P4", "P5", "P6", "P7",
	"P8", "P9", "P10", "P11", "P12", "P13", "P14", "P15",
}

// gpuMetrics are the metrics of GPUs and their MIG instances. Most are measure sets, even with a single field, because
// a measure set can keep the chart of an unavailable reading and leave a gap in it.
type gpuMetrics struct {
	meter metrix.SnapshotMeter

	pcie             metrix.SnapshotMeasureSetGauge
	clock            metrix.SnapshotMeasureSetGauge
	temperature      metrix.SnapshotMeasureSetGauge
	memory           metrix.SnapshotMeasureSetGauge
	performanceState metrix.StateSetInstrument
	optional         []optionalReading
	migMode          metrix.SnapshotMeasureSetGauge
	migMemory        metrix.SnapshotMeasureSetGauge
}

// optionalReading is a reading that some GPUs do not support. Those GPUs have no chart for it.
type optionalReading struct {
	metric metrix.SnapshotMeasureSetGauge
	value  func(*gpuInfo) string
}

func newGPUMetrics(store metrix.CollectorStore) gpuMetrics {
	meter := store.Write().SnapshotMeter("")

	measureSet := func(name string, fields ...string) metrix.SnapshotMeasureSetGauge {
		specs := make([]metrix.MeasureFieldSpec, len(fields))
		for i, field := range fields {
			specs[i].Name = field
		}
		return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...))
	}
	optional := func(name string, value func(*gpuInfo) string) optionalReading {
		return optionalReading{
			metric: measureSet(name, "value"),
			value:  value,
		}
	}
	memoryFields := []string{"fb_free", "fb_used", "fb_reserved", "bar1_free", "bar1_used"}

	return gpuMetrics{
		meter:            meter,
		pcie:             measureSet("gpu_pcie", "rx", "tx", "rx_utilization", "tx_utilization"),
		clock:            measureSet("gpu_clock", "graphics", "video", "sm", "memory"),
		temperature:      measureSet("gpu_temperature", "value"),
		memory:           measureSet("gpu_memory", memoryFields...),
		performanceState: meter.StateSet("gpu_performance_state", metrix.WithStateSetStates(performanceStates...)),
		optional: []optionalReading{
			optional("gpu_fan_speed", func(gpu *gpuInfo) string { return gpu.FanSpeed }),
			optional("gpu_utilization", func(gpu *gpuInfo) string { return gpu.GPUUtil }),
			optional("gpu_memory_utilization", func(gpu *gpuInfo) string { return gpu.MemoryUtil }),
			optional("gpu_decoder_utilization", func(gpu *gpuInfo) string { return gpu.DecoderUtil }),
			optional("gpu_encoder_utilization", func(gpu *gpuInfo) string { return gpu.EncoderUtil }),
			optional("gpu_voltage", func(gpu *gpuInfo) string { return gpu.Voltage }),
			optional("gpu_power_draw", (*gpuInfo).powerDraw),
		},
		migMode:   measureSet("gpu_mig", "enabled", "disabled", "devices"),
		migMemory: measureSet("mig_memory", memoryFields...),
	}
}
