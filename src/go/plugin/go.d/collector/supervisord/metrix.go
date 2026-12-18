// SPDX-License-Identifier: GPL-3.0-or-later

package supervisord

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type groupMetrics struct {
	counts  metrix.SnapshotMeasureSetGauge
	process metrix.SnapshotMeasureSetGauge
}

func newCountsGauge(meter metrix.SnapshotMeter, name string) metrix.SnapshotMeasureSetGauge {
	return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(
		metrix.MeasureFieldSpec{Name: "running"},
		metrix.MeasureFieldSpec{Name: "non_running"},
	))
}

func newGroupMetrics(meter metrix.SnapshotMeter, prefix string) groupMetrics {
	return groupMetrics{
		counts: newCountsGauge(meter, prefix),
		process: meter.MeasureSetGauge(prefix+"_process", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{Name: "state_code"},
			metrix.MeasureFieldSpec{Name: "exit_status"},
			metrix.MeasureFieldSpec{Name: "uptime"},
			metrix.MeasureFieldSpec{Name: "downtime"},
		)),
	}
}

func (n processCounts) observe(gauge metrix.SnapshotMeasureSetGauge) {
	gauge.ObservePoint(metrix.MeasureSetPoint{Values: []float64{float64(n.running), float64(n.nonRunning)}})
}

func (c *Collector) observeProcess(p processStatus) {
	var uptime, downtime int
	if isProcRunning(p) {
		uptime = p.now - p.start
	} else if p.stop != 0 {
		downtime = p.now - p.stop
	}
	labels := c.meter.LabelSet(metrix.Label{Key: "process", Value: p.name})
	// Publish in declaration order without a field map for each process.
	c.groups[p.group].process.ObservePoint(metrix.MeasureSetPoint{Values: []float64{
		float64(p.state), float64(p.exitStatus), float64(uptime), float64(downtime),
	}}, labels)
}
