// SPDX-License-Identifier: GPL-3.0-or-later

package adaptecraid

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Write every known device, leaving gaps for missing devices and readings.
func (c *Collector) writeMetrics(devices deviceSnapshot) {
	for number, labels := range c.logical {
		ok, critical := math.NaN(), math.NaN()
		if ld := devices.logical[number]; ld != nil {
			ok, critical = healthValues(isOkLDStatus(ld))
		}
		c.metrics.logical.ObserveFields(map[string]metrix.SampleValue{
			"ok":       ok,
			"critical": critical,
		}, labels)
	}

	for number, charts := range c.physical {
		ok, critical := math.NaN(), math.NaN()
		warnings, temperature := math.NaN(), math.NaN()
		if pd := devices.physical[number]; pd != nil {
			ok, critical = healthValues(isOkPDState(pd))
			warnings, temperature = pd.smartWarnings, pd.temperature
		}
		c.metrics.physical.ObserveFields(map[string]metrix.SampleValue{
			"ok":             ok,
			"critical":       critical,
			"smart_warnings": warnings,
		}, charts.labels)
		if charts.temperature {
			c.metrics.temperature.ObserveFields(map[string]metrix.SampleValue{
				"celsius": temperature,
			}, charts.labels)
		}
	}
}

func healthValues(healthy bool) (ok, critical float64) {
	if healthy {
		return 1, 0
	}
	return 0, 1
}
