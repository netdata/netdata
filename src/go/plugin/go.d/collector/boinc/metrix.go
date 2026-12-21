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

func newTaskMetrics(store metrix.CollectorStore) taskMetrics {
	meter := store.Write().SnapshotMeter("")
	return taskMetrics{
		total:           meter.Gauge("tasks_total"),
		active:          meter.Gauge("tasks_active"),
		taskState:       newStateGauges(meter, "task_state", resultStates[:]),
		activeTaskState: newStateGauges(meter, "active_task_state", activeTaskStates[:]),
		schedulerState:  newStateGauges(meter, "scheduler_state", schedulerStates[:]),
	}
}

// Both gauges and counts are indexed by the BOINC state code.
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

func (g stateGauges) observe(counts []float64) {
	for code, gauge := range g {
		if gauge != nil {
			gauge.Observe(counts[code])
		}
	}
}

func (m *taskMetrics) observe(results []boincReplyResult) {
	var active float64
	var tasks [len(resultStates)]float64
	var execution [len(activeTaskStates)]float64
	var scheduling [len(schedulerStates)]float64

	for _, result := range results {
		countState(tasks[:], result.State)
		if task := result.ActiveTask; task != nil {
			active++
			countState(execution[:], task.ActiveTaskState)
			countState(scheduling[:], task.SchedulerState)
		}
	}

	m.total.Observe(float64(len(results)))
	m.active.Observe(active)
	m.taskState.observe(tasks[:])
	m.activeTaskState.observe(execution[:])
	m.schedulerState.observe(scheduling[:])
}

func countState(counts []float64, code int) {
	if code >= 0 && code < len(counts) {
		counts[code]++
	}
}
