// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package adaptecraid

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// writeMetrics writes every tracked device, so a device that the report does not list keeps its charts.
func (c *Collector) writeMetrics(report *deviceReport) {
	for number, labels := range c.logicalDevices {
		c.mx.writeLogicalDevice(labels, report.logical[number])
	}
	for number, tracked := range c.physicalDevices {
		c.mx.writePhysicalDevice(tracked, report.physical[number])
	}
}

// writeLogicalDevice writes gaps when device is nil.
func (m *deviceMetrics) writeLogicalDevice(labels metrix.LabelSet, device *logicalDevice) {
	ok, critical := math.NaN(), math.NaN()
	if device != nil {
		ok, critical = healthValues(device.healthy())
	}

	m.logicalDevice.ObserveFields(map[string]metrix.SampleValue{
		"ok":       ok,
		"critical": critical,
	}, labels)
}

// writePhysicalDevice writes gaps when device is nil.
func (m *deviceMetrics) writePhysicalDevice(tracked trackedPhysicalDevice, device *physicalDevice) {
	ok, critical := math.NaN(), math.NaN()
	smartWarnings, temperature := math.NaN(), math.NaN()
	if device != nil {
		ok, critical = healthValues(device.healthy())
		smartWarnings, temperature = device.smartWarnings, device.temperature
	}

	m.physicalDevice.ObserveFields(map[string]metrix.SampleValue{
		"ok":             ok,
		"critical":       critical,
		"smart_warnings": smartWarnings,
	}, tracked.labels)
	if tracked.hasTemperature {
		m.physicalTemperature.ObserveFields(map[string]metrix.SampleValue{
			"celsius": temperature,
		}, tracked.labels)
	}
}

func healthValues(healthy bool) (ok, critical metrix.SampleValue) {
	if healthy {
		return 1, 0
	}
	return 0, 1
}
