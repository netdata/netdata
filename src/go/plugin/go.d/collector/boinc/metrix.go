// SPDX-License-Identifier: GPL-3.0-or-later

package boinc

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type taskMetrics struct {
	total           metrix.SnapshotGauge
	active          metrix.SnapshotGauge
	taskState       stateGauges
	activeTaskState stateGauges
	schedulerState  stateGauges
}

func newTaskMetrics(meter metrix.SnapshotMeter) taskMetrics {
	return taskMetrics{
		total:           meter.Gauge("tasks_total"),
		active:          meter.Gauge("tasks_active"),
		taskState:       newStateGauges(meter, "task_state", resultStates[:]),
		activeTaskState: newStateGauges(meter, "active_task_state", activeTaskStates[:]),
		schedulerState:  newStateGauges(meter, "scheduler_state", schedulerStates[:]),
	}
}

// stateGauges is indexed by the BOINC state code. Codes without a name have no gauge.
type stateGauges []metrix.SnapshotGauge

func newStateGauges(meter metrix.SnapshotMeter, prefix string, states []string) stateGauges {
	gauges := make(stateGauges, len(states))
	for code, name := range states {
		if name != "" {
			gauges[code] = meter.Gauge(prefix + "_" + name)
		}
	}
	return gauges
}
