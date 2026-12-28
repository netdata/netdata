// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package adaptecraid

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type trackedPhysicalDevice struct {
	labels         metrix.LabelSet
	hasTemperature bool
}

// trackDevices adds the devices that are reported for the first time. That first report fixes the labels of a device
// and whether it has a temperature chart. A device stays tracked until the job stops: while the reports do not list it,
// its charts show gaps.
func (c *Collector) trackDevices(report *deviceReport) {
	for number, device := range report.logical {
		if _, ok := c.logicalDevices[number]; !ok {
			c.logicalDevices[number] = c.mx.logicalDeviceLabels(number, device)
		}
	}

	for number, device := range report.physical {
		if _, ok := c.physicalDevices[number]; !ok {
			c.physicalDevices[number] = trackedPhysicalDevice{
				labels:         c.mx.physicalDeviceLabels(number, device),
				hasTemperature: !math.IsNaN(device.temperature),
			}
		}
	}
}
