// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package w1sensor

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// writeTemperatures writes every tracked sensor, so a missing sensor keeps its chart, with a gap.
func (c *Collector) writeTemperatures(readings map[string]int64) {
	for id, labels := range c.sensors {
		value := math.NaN()
		if temperature, ok := readings[id]; ok {
			value = float64(temperature)
		}
		c.mx.temperature.ObservePoint(metrix.MeasureSetPoint{
			Values: []metrix.SampleValue{value},
		}, labels)
	}
}
