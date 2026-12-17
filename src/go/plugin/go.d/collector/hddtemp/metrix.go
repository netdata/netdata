// SPDX-License-Identifier: GPL-3.0-or-later

package hddtemp

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

var sensorStates = [...]string{"ok", "err", "na", "unk", "nos", "slp"}

// Both charts need gaps, including every status dimension when a disk is absent.
// A StateSet cannot represent an unavailable sensor with all dimensions empty.
type diskMetrics struct {
	meter       metrix.SnapshotMeter
	status      metrix.SnapshotMeasureSetGauge
	temperature metrix.SnapshotMeasureSetGauge
}

func newDiskMetrics(store metrix.CollectorStore) diskMetrics {
	meter := store.Write().SnapshotMeter("")
	fields := make([]metrix.MeasureFieldSpec, len(sensorStates))
	for i, state := range sensorStates {
		fields[i].Name = state
	}

	celsius := metrix.WithMeasureSetFields(metrix.MeasureFieldSpec{
		Name: "celsius",
	})
	return diskMetrics{
		meter:       meter,
		status:      meter.MeasureSetGauge("disk_sensor_status", metrix.WithMeasureSetFields(fields...)),
		temperature: meter.MeasureSetGauge("disk_temperature", celsius),
	}
}

func (c *Collector) writeMetrics(readings map[string]diskReading) {
	// ObservePoint copies its values, so the same two buffers serve every disk in this poll.
	status := metrix.MeasureSetPoint{
		Values: make([]float64, len(sensorStates)),
	}
	temperature := metrix.MeasureSetPoint{
		Values: make([]float64, 1),
	}
	for id, charts := range c.disks {
		reading, present := readings[id]
		for i, state := range sensorStates {
			switch {
			case !present:
				status.Values[i] = math.NaN()
			case reading.status == state:
				status.Values[i] = 1
			default:
				status.Values[i] = 0
			}
		}
		c.metrics.status.ObservePoint(status, charts.statusLabels...)

		if charts.temperatureLabels != nil {
			temperature.Values[0] = math.NaN()
			if reading.hasTemperature {
				temperature.Values[0] = float64(reading.temperature)
			}
			c.metrics.temperature.ObservePoint(temperature, charts.temperatureLabels...)
		}
	}
}
