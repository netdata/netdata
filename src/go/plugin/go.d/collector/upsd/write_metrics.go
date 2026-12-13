// SPDX-License-Identifier: GPL-3.0-or-later

package upsd

import (
	"math"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) writeMetrics(units []upsUnit) {
	point := metrix.MeasureSetPoint{
		Values: make([]float64, 1),
	}
	for _, ups := range units {
		charts := c.charts[ups.name]
		for i, variable := range readingVariables {
			if charts.readings[i] {
				point.Values[0] = ups.reading(variable.name)
				c.metrics.readings[i].ObservePoint(point, charts.labels...)
			}
		}
		if charts.outputPower {
			point.Values[0] = ups.outputPower()
			c.metrics.outputPower.ObservePoint(point, charts.labels...)
		}
		status := statusValues(ups)
		c.metrics.status.ObservePoint(metrix.MeasureSetPoint{
			Values: status[:],
		}, charts.labels...)
	}
}

// statusValues sets each ups.status flag to 1 or 0. A UPS without ups.status gets a gap in every flag.
func statusValues(ups upsUnit) [len(statusFlags)]float64 {
	var values [len(statusFlags)]float64
	status, ok := ups.vars[varUpsStatus]
	if !ok {
		for i := range values {
			values[i] = math.NaN()
		}
		return values
	}
	for flag := range strings.FieldsSeq(status) {
		i := slices.Index(statusFlags[:], flag)
		if i < 0 {
			i = len(values) - 1
		}
		values[i] = 1
	}
	return values
}
