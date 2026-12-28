// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package nvidia_smi

import (
	"math"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *gpuMetrics) writeGPU(gpu *trackedGPU, info *gpuInfo) {
	m.writePCIe(gpu, info)
	m.writeClocks(gpu, info)
	writeReading(m.temperature, info.Temperature, gpu.labels)
	m.memory.ObserveFields(memoryReadings(info.FBMemory, info.BAR1Memory), gpu.labels)
	m.writePerformanceState(gpu, info)
	for _, reading := range gpu.readings {
		writeReading(reading.metric, reading.value(info), gpu.labels)
	}
	if gpu.hasMIGMode {
		m.writeMIGMode(gpu, info)
	}
	m.writeMIGMemory(gpu, info)
}

func (m *gpuMetrics) writePCIe(gpu *trackedGPU, info *gpuInfo) {
	const kib = 1024
	rx, tx := parseReading(info.RxUtil)*kib, parseReading(info.TxUtil)*kib
	maxRate := info.maxPCIeRate()
	m.pcie.ObserveFields(map[string]metrix.SampleValue{
		"rx":             rx,
		"tx":             tx,
		"rx_utilization": pcieUtilization(rx, maxRate),
		"tx_utilization": pcieUtilization(tx, maxRate),
	}, gpu.labels)
}

// pcieUtilization returns hundredths of a percent; the chart divides them by 100. A transfer direction without a
// reading counts as idle when the link capacity is known.
func pcieUtilization(rate, maxRate float64) float64 {
	if math.IsNaN(rate) {
		rate = 0
	}
	return rate * 100 / maxRate * 100
}

func (m *gpuMetrics) writeClocks(gpu *trackedGPU, info *gpuInfo) {
	m.clock.ObserveFields(map[string]metrix.SampleValue{
		"graphics": parseReading(info.GraphicsClock),
		"video":    parseReading(info.VideoClock),
		"sm":       parseReading(info.SMClock),
		"memory":   parseReading(info.MemoryClock),
	}, gpu.labels)
}

// writePerformanceState clears every state when the GPU reports none or an unknown one.
func (m *gpuMetrics) writePerformanceState(gpu *trackedGPU, info *gpuInfo) {
	var point metrix.StateSetPoint
	if slices.Contains(performanceStates, info.PerformanceState) {
		point.States = map[string]bool{info.PerformanceState: true}
	}
	m.performanceState.ObserveStateSet(point, gpu.labels)
}

// writeMIGMode uses a measure set for the mode because a state set cannot represent an unavailable mode.
func (m *gpuMetrics) writeMIGMode(gpu *trackedGPU, info *gpuInfo) {
	enabled, disabled, devices := math.NaN(), math.NaN(), math.NaN()
	if isValidValue(info.MIGMode) {
		enabled, disabled, devices = 0, 0, float64(len(info.MIGDevices))
		switch strings.ToLower(info.MIGMode) {
		case "enabled":
			enabled = 1
		case "disabled":
			disabled = 1
		}
	}
	m.migMode.ObserveFields(map[string]metrix.SampleValue{
		"enabled":  enabled,
		"disabled": disabled,
		"devices":  devices,
	}, gpu.labels)
}

// writeMIGMemory writes one point per GPU instance. The compute instances of a GPU instance share its memory but are
// listed as separate devices, so the last available value of each field wins.
func (m *gpuMetrics) writeMIGMemory(gpu *trackedGPU, info *gpuInfo) {
	instances := make(map[string]map[string]metrix.SampleValue)
	for _, device := range info.MIGDevices {
		id := device.GPUInstanceID
		if !isValidValue(id) {
			continue
		}
		readings := memoryReadings(device.FBMemory, device.BAR1Memory)
		for field, previous := range instances[id] {
			if math.IsNaN(readings[field]) {
				readings[field] = previous
			}
		}
		instances[id] = readings
	}

	for id, readings := range instances {
		m.migMemory.ObserveFields(readings, m.meter.LabelSet(
			metrix.Label{
				Key:   "gpu_uuid",
				Value: gpu.uuid,
			},
			metrix.Label{
				Key:   "gpu_product_name",
				Value: gpu.productName,
			},
			metrix.Label{
				Key:   "gpu_instance_id",
				Value: id,
			},
		))
	}
}

func memoryReadings(fb, bar1 memoryUsage) map[string]metrix.SampleValue {
	const mib = 1024 * 1024
	return map[string]metrix.SampleValue{
		"fb_free":     parseReading(fb.Free) * mib,
		"fb_used":     parseReading(fb.Used) * mib,
		"fb_reserved": parseReading(fb.Reserved) * mib,
		"bar1_free":   parseReading(bar1.Free) * mib,
		"bar1_used":   parseReading(bar1.Used) * mib,
	}
}

func writeReading(metric metrix.SnapshotMeasureSetGauge, value string, labels metrix.LabelSet) {
	metric.ObservePoint(metrix.MeasureSetPoint{
		Values: []metrix.SampleValue{parseReading(value)},
	}, labels)
}
