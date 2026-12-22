// SPDX-License-Identifier: GPL-3.0-or-later

package gearman

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

func (c *Collector) writeMetrics(stats serverStats) {
	m := &c.metrics
	// ObservePoint copies the counts. Reuse one point instead of allocating a map per row.
	point := metrix.MeasureSetPoint{
		Values: make([]metrix.SampleValue, 3),
	}

	var running, waiting int64
	for _, row := range stats.status {
		queued, active, workers := row.counts[0], row.counts[1], row.counts[2]
		running += active
		waiting += queued - active

		if row.owner.name == row.name {
			point.Values[0] = float64(active)
			point.Values[1] = float64(queued - active)
			point.Values[2] = float64(workers)
			m.functionStatus.ObservePoint(point, row.owner.labels...)
		}
	}
	point.Values[0] = float64(running)
	point.Values[1] = float64(waiting)
	m.jobs.ObservePoint(metrix.MeasureSetPoint{
		Values: point.Values[:2],
	})

	var totals [3]int64
	for _, row := range stats.priority {
		for i, count := range row.counts {
			totals[i] += count
			point.Values[i] = float64(count)
		}
		if row.owner.name == row.name {
			m.functionPriority.ObservePoint(point, row.owner.labels...)
		}
	}
	for i, count := range totals {
		point.Values[i] = float64(count)
	}
	m.priority.ObservePoint(point)
}
