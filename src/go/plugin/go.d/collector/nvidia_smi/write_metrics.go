// SPDX-License-Identifier: GPL-3.0-or-later

package nvidia_smi

import (
	"math"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *gpuMetrics) writeGPU(gpu *gpuInfo, charts *gpuCharts) {
	labels := charts.labels
	rx, tx := parseReading(gpu.RxUtil)*1024, parseReading(gpu.TxUtil)*1024
	maxBW := calcMaxPCIEBandwidth(gpu)
	m.readings.ObserveFields(map[string]float64{
		"pcie_rx":             math.Trunc(rx),
		"pcie_tx":             math.Trunc(tx),
		"pcie_rx_utilization": pcieUtilization(rx, maxBW),
		"pcie_tx_utilization": pcieUtilization(tx, maxBW),
		"temperature":         math.Trunc(parseReading(gpu.Temperature)),
		"graphics_clock":      math.Trunc(parseReading(gpu.GraphicsClock)),
		"video_clock":         math.Trunc(parseReading(gpu.VideoClock)),
		"sm_clock":            math.Trunc(parseReading(gpu.SMClock)),
		"memory_clock":        math.Trunc(parseReading(gpu.MemoryClock)),
	}, labels)
	m.memory.ObserveFields(memoryReadings(gpu.FBMemory, gpu.BAR1Memory), labels)

	// Unknown performance states leave all P-state flags clear.
	var state metrix.StateSetPoint
	if slices.Contains(performanceStates, gpu.PerformanceState) {
		state.States = map[string]bool{gpu.PerformanceState: true}
	}
	m.performance.ObserveStateSet(state, labels)

	write := func(metric metrix.SnapshotMeasureSetGauge, value string) {
		metric.ObservePoint(metrix.MeasureSetPoint{
			Values: []float64{math.Trunc(parseReading(value))},
		}, labels)
	}
	if charts.fan {
		write(m.fan, gpu.FanSpeed)
	}
	if charts.utilization {
		write(m.utilization, gpu.GPUUtil)
	}
	if charts.memoryUtilization {
		write(m.memoryUtilization, gpu.MemoryUtil)
	}
	if charts.decoder {
		write(m.decoder, gpu.DecoderUtil)
	}
	if charts.encoder {
		write(m.encoder, gpu.EncoderUtil)
	}
	if charts.voltage {
		write(m.voltage, gpu.Voltage)
	}
	if charts.power {
		write(m.power, gpu.powerDraw())
	}
	if charts.mig {
		m.writeMIGMode(gpu, labels)
	}
}

// A missing mode makes both flags and the count unavailable. A StateSet cannot represent those gaps.
func (m *gpuMetrics) writeMIGMode(gpu *gpuInfo, labels metrix.LabelSet) {
	var enabled, disabled, count float64
	if isValidValue(gpu.MIGMode) {
		switch strings.ToLower(gpu.MIGMode) {
		case "enabled":
			enabled = 1
		case "disabled":
			disabled = 1
		}
		count = float64(len(gpu.MIGDevices))
	} else {
		enabled, disabled, count = math.NaN(), math.NaN(), math.NaN()
	}
	m.mig.ObserveFields(map[string]float64{
		"enabled":  enabled,
		"disabled": disabled,
		"devices":  count,
	}, labels)
}

// Preserve the existing PCIe convention. With a known link capacity an unavailable
// transfer direction has zero utilization, while its byte rate remains a gap.
func pcieUtilization(rate, maxBW float64) float64 {
	if maxBW <= 0 || math.IsNaN(maxBW) {
		return math.NaN()
	}
	if math.IsNaN(rate) {
		return 0
	}
	return math.Trunc(rate * 100 / maxBW * 100)
}

// Several compute instances can share a GPU instance. The charts identify the GPU
// instance, so keep the last valid reading of each field within this sample.
func (m *gpuMetrics) writeMIGDevices(gpu *gpuInfo, labels map[migKey]metrix.LabelSet) {
	instances := make(map[migKey]map[string]float64)
	for _, device := range gpu.MIGDevices {
		key := migKey{
			uuid:       gpu.UUID,
			instanceID: device.GPUInstanceID,
		}
		if _, ok := labels[key]; !ok {
			continue
		}
		values := memoryReadings(device.FBMemory, device.BAR1Memory)
		if previous := instances[key]; previous != nil {
			for field, v := range values {
				if math.IsNaN(v) {
					values[field] = previous[field]
				}
			}
		}
		instances[key] = values
	}
	for key, values := range instances {
		m.migMemory.ObserveFields(values, labels[key])
	}
}

func memoryReadings(fb, bar1 memoryUsage) map[string]float64 {
	const mib = 1024 * 1024
	return map[string]float64{
		"fb_free":     math.Trunc(parseReading(fb.Free) * mib),
		"fb_used":     math.Trunc(parseReading(fb.Used) * mib),
		"fb_reserved": math.Trunc(parseReading(fb.Reserved) * mib),
		"bar1_free":   math.Trunc(parseReading(bar1.Free) * mib),
		"bar1_used":   math.Trunc(parseReading(bar1.Used) * mib),
	}
}
