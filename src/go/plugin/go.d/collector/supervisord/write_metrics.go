// SPDX-License-Identifier: GPL-3.0-or-later

package supervisord

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

func (c *Collector) writeProcessCounts(byGroup map[string]processCounts) {
	var total processCounts
	for name, counts := range byGroup {
		observeProcessCounts(c.groups[name].counts, counts)
		total.running += counts.running
		total.nonRunning += counts.nonRunning
	}
	observeProcessCounts(c.summary, total)
}

func observeProcessCounts(gauge metrix.SnapshotMeasureSetGauge, counts processCounts) {
	// Values follow the field order of newProcessCountsGauge.
	gauge.ObservePoint(metrix.MeasureSetPoint{
		Values: []float64{float64(counts.running), float64(counts.nonRunning)},
	})
}

func (c *Collector) writeProcess(p processStatus) {
	labels := c.meter.LabelSet(metrix.Label{
		Key:   "process",
		Value: p.name,
	})
	// Values follow the field order of newGroupMetrics. A value slice needs no field map for each process.
	c.groups[p.group].processes.ObservePoint(metrix.MeasureSetPoint{
		Values: []float64{
			float64(p.state), float64(p.exitStatus), float64(p.uptime()), float64(p.downtime()),
		},
	}, labels)
}
