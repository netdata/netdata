// SPDX-License-Identifier: GPL-3.0-or-later

package gearman

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) writeMetrics(stats *serverStats) {
	c.serverMetrics.write(stats)

	for _, fn := range stats.status {
		if labels, ok := c.chartedFunctionLabels(fn.name); ok {
			c.functionMetrics.writeStatus(fn, labels)
		}
	}
	for _, fn := range stats.priorityStatus {
		if labels, ok := c.chartedFunctionLabels(fn.name); ok {
			c.functionMetrics.writePriority(fn, labels)
		}
	}
}

// write adds up the jobs of all functions, also of those without charts.
func (m *serverMetrics) write(stats *serverStats) {
	var running, waiting int64
	for _, fn := range stats.status {
		running += fn.running
		waiting += fn.jobs - fn.running
	}
	m.jobs.ObservePoint(measurePoint(running, waiting))

	var high, normal, low int64
	for _, fn := range stats.priorityStatus {
		high += fn.high
		normal += fn.normal
		low += fn.low
	}
	m.priority.ObservePoint(measurePoint(high, normal, low))
}

func (m *functionMetrics) writeStatus(fn functionStatus, labels metrix.LabelSet) {
	m.status.ObservePoint(measurePoint(fn.running, fn.jobs-fn.running, fn.workers), labels)
}

func (m *functionMetrics) writePriority(fn functionPriorityStatus, labels metrix.LabelSet) {
	m.priority.ObservePoint(measurePoint(fn.high, fn.normal, fn.low), labels)
}

// measurePoint takes the values in the order of the measure set fields.
func measurePoint(values ...int64) metrix.MeasureSetPoint {
	point := metrix.MeasureSetPoint{
		Values: make([]metrix.SampleValue, len(values)),
	}
	for i, value := range values {
		point.Values[i] = float64(value)
	}
	return point
}
