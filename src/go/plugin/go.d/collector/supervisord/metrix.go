// SPDX-License-Identifier: GPL-3.0-or-later

package supervisord

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

const summaryMetricPrefix = "summary"

// groupMetrics holds the instruments of one process group.
type groupMetrics struct {
	counts    metrix.SnapshotMeasureSetGauge // running and non-running processes
	processes metrix.SnapshotMeasureSetGauge // readings of each process, labeled with the process name
}

func newProcessCountsGauge(meter metrix.SnapshotMeter, metricPrefix string) metrix.SnapshotMeasureSetGauge {
	return meter.MeasureSetGauge(metricPrefix, metrix.WithMeasureSetFields(
		metrix.MeasureFieldSpec{
			Name: "running",
		},
		metrix.MeasureFieldSpec{
			Name: "non_running",
		},
	))
}

func newGroupMetrics(meter metrix.SnapshotMeter, metricPrefix string) groupMetrics {
	return groupMetrics{
		counts: newProcessCountsGauge(meter, metricPrefix),
		processes: meter.MeasureSetGauge(metricPrefix+"_process", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "state_code",
			},
			metrix.MeasureFieldSpec{
				Name: "exit_status",
			},
			metrix.MeasureFieldSpec{
				Name: "uptime",
			},
			metrix.MeasureFieldSpec{
				Name: "downtime",
			},
		)),
	}
}
