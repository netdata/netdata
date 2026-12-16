// SPDX-License-Identifier: GPL-3.0-or-later

package adaptecraid

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type physicalDeviceCharts struct {
	labels      metrix.LabelSet
	temperature bool
}

// The first report for each device number fixes its labels and temperature support
// for the life of the job. That report can come from Check before the first poll.
func (c *Collector) rememberDevices(devices deviceSnapshot) {
	for number, ld := range devices.logical {
		if _, ok := c.logical[number]; ok {
			continue
		}
		c.logical[number] = c.metrics.meter.LabelSet(
			metrix.Label{
				Key:   "ld_number",
				Value: number,
			},
			metrix.Label{
				Key:   "ld_name",
				Value: ld.name,
			},
			metrix.Label{
				Key:   "raid_level",
				Value: ld.raidLevel,
			},
		)
	}

	for number, pd := range devices.physical {
		if _, ok := c.physical[number]; ok {
			continue
		}
		c.physical[number] = physicalDeviceCharts{
			labels: c.metrics.meter.LabelSet(
				metrix.Label{
					Key:   "pd_number",
					Value: number,
				},
				metrix.Label{
					Key:   "location",
					Value: pd.location,
				},
				metrix.Label{
					Key:   "vendor",
					Value: pd.vendor,
				},
				metrix.Label{
					Key:   "model",
					Value: pd.model,
				},
			),
			temperature: !math.IsNaN(pd.temperature),
		}
	}
}
