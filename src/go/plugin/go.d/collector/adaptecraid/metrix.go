// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package adaptecraid

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// deviceMetrics are measure sets because they can leave a gap for a missing device or reading. A state set cannot: it
// would show a missing device as neither ok nor critical.
type deviceMetrics struct {
	meter metrix.SnapshotMeter

	logicalDevice       metrix.SnapshotMeasureSetGauge
	physicalDevice      metrix.SnapshotMeasureSetGauge
	physicalTemperature metrix.SnapshotMeasureSetGauge
}

func newDeviceMetrics(store metrix.CollectorStore) deviceMetrics {
	meter := store.Write().SnapshotMeter("")

	measureSet := func(name string, fields ...string) metrix.SnapshotMeasureSetGauge {
		specs := make([]metrix.MeasureFieldSpec, len(fields))
		for i, field := range fields {
			specs[i].Name = field
		}
		return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...))
	}

	return deviceMetrics{
		meter:               meter,
		logicalDevice:       measureSet("logical_device", "ok", "critical"),
		physicalDevice:      measureSet("physical_device", "ok", "critical", "smart_warnings"),
		physicalTemperature: measureSet("physical_device_temperature", "celsius"),
	}
}

func (m *deviceMetrics) logicalDeviceLabels(number string, device *logicalDevice) metrix.LabelSet {
	return m.meter.LabelSet(
		metrix.Label{
			Key:   "ld_number",
			Value: number,
		},
		metrix.Label{
			Key:   "ld_name",
			Value: device.name,
		},
		metrix.Label{
			Key:   "raid_level",
			Value: device.raidLevel,
		},
	)
}

func (m *deviceMetrics) physicalDeviceLabels(number string, device *physicalDevice) metrix.LabelSet {
	return m.meter.LabelSet(
		metrix.Label{
			Key:   "pd_number",
			Value: number,
		},
		metrix.Label{
			Key:   "location",
			Value: device.location,
		},
		metrix.Label{
			Key:   "vendor",
			Value: device.vendor,
		},
		metrix.Label{
			Key:   "model",
			Value: device.model,
		},
	)
}
