// SPDX-License-Identifier: GPL-3.0-or-later

package nvidia_smi

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

var performanceStates = []string{
	"P0", "P1", "P2", "P3", "P4", "P5", "P6", "P7",
	"P8", "P9", "P10", "P11", "P12", "P13", "P14", "P15",
}

// Each optional reading has its own MeasureSet so it can be absent on an unsupported GPU
// and report a gap on a GPU that temporarily has no reading.
type gpuMetrics struct {
	meter                               metrix.SnapshotMeter
	readings                            metrix.SnapshotMeasureSetGauge
	memory, migMemory                   metrix.SnapshotMeasureSetGauge
	fan, utilization, memoryUtilization metrix.SnapshotMeasureSetGauge
	decoder, encoder, voltage, power    metrix.SnapshotMeasureSetGauge
	mig                                 metrix.SnapshotMeasureSetGauge
	performance                         metrix.StateSetInstrument
}

func newGPUMetrics(store metrix.CollectorStore) gpuMetrics {
	meter := store.Write().SnapshotMeter("")
	fields := func(names ...string) metrix.InstrumentOption {
		specs := make([]metrix.MeasureFieldSpec, len(names))
		for i, name := range names {
			specs[i].Name = name
		}
		return metrix.WithMeasureSetFields(specs...)
	}
	value := fields("value")
	memory := fields("fb_free", "fb_used", "fb_reserved", "bar1_free", "bar1_used")
	return gpuMetrics{
		meter: meter,
		readings: meter.MeasureSetGauge("gpu", fields(
			"pcie_rx", "pcie_tx", "pcie_rx_utilization", "pcie_tx_utilization", "temperature",
			"graphics_clock", "video_clock", "sm_clock", "memory_clock",
		)),
		memory:            meter.MeasureSetGauge("gpu_memory", memory),
		migMemory:         meter.MeasureSetGauge("mig_memory", memory),
		fan:               meter.MeasureSetGauge("gpu_fan_speed", value),
		utilization:       meter.MeasureSetGauge("gpu_utilization", value),
		memoryUtilization: meter.MeasureSetGauge("gpu_memory_utilization", value),
		decoder:           meter.MeasureSetGauge("gpu_decoder_utilization", value),
		encoder:           meter.MeasureSetGauge("gpu_encoder_utilization", value),
		voltage:           meter.MeasureSetGauge("gpu_voltage", value),
		power:             meter.MeasureSetGauge("gpu_power_draw", value),
		mig:               meter.MeasureSetGauge("gpu_mig", fields("enabled", "disabled", "devices")),
		performance:       meter.StateSet("gpu_performance_state", metrix.WithStateSetStates(performanceStates...)),
	}
}
