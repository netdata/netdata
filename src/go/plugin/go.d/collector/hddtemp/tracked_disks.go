// SPDX-License-Identifier: GPL-3.0-or-later

package hddtemp

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// trackedDisk holds the labels of the charts of one disk. Each chart keeps the model that was reported when the chart
// first appeared. The two can differ: the daemon reports the model of a disk that it cannot open as "???".
type trackedDisk struct {
	statusLabels metrix.LabelSet

	hasTemperature    bool
	temperatureLabels metrix.LabelSet // set with hasTemperature
}

// trackDisks adds the disks that are reported for the first time. A disk gets its temperature chart with its first
// temperature, which can be much later if the disk sleeps. It stays tracked until the job stops: while a reading is
// missing, its chart shows gaps.
func (c *Collector) trackDisks(readings map[string]*diskReading) {
	for id, reading := range readings {
		disk, ok := c.disks[id]
		if !ok {
			disk = &trackedDisk{
				statusLabels: c.mx.diskLabels(id, reading.model),
			}
			c.disks[id] = disk
		}
		if !disk.hasTemperature && !math.IsNaN(reading.temperature) {
			disk.hasTemperature = true
			disk.temperatureLabels = c.mx.diskLabels(id, reading.model)
		}
	}
}
