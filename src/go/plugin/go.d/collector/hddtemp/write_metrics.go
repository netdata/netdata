// SPDX-License-Identifier: GPL-3.0-or-later

package hddtemp

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// writeMetrics writes every tracked disk, so a disk that the daemon does not report keeps its charts.
func (c *Collector) writeMetrics(readings map[string]*diskReading) {
	for id, disk := range c.disks {
		reading := readings[id]
		c.mx.writeSensorStatus(disk, reading)
		if disk.hasTemperature {
			c.mx.writeTemperature(disk, reading)
		}
	}
}

// writeSensorStatus writes gaps when reading is nil.
func (m *diskMetrics) writeSensorStatus(disk *trackedDisk, reading *diskReading) {
	values := make(map[string]metrix.SampleValue, len(sensorStatuses))
	for _, status := range sensorStatuses {
		switch {
		case reading == nil:
			values[status] = math.NaN()
		case reading.status == status:
			values[status] = 1
		default:
			values[status] = 0
		}
	}
	m.sensorStatus.ObserveFields(values, disk.statusLabels)
}

// writeTemperature writes a gap when reading is nil or has no temperature.
func (m *diskMetrics) writeTemperature(disk *trackedDisk, reading *diskReading) {
	temperature := math.NaN()
	if reading != nil {
		temperature = reading.temperature
	}
	m.temperature.ObserveFields(map[string]metrix.SampleValue{
		"celsius": temperature,
	}, disk.temperatureLabels)
}
