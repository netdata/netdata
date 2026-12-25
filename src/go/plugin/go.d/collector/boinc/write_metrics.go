// SPDX-License-Identifier: GPL-3.0-or-later

package boinc

// write counts the tasks of one get_results reply. A task counts once in each of the two active task charts.
func (m *taskMetrics) write(results []taskResult) {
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

// countState ignores codes that the client may add in later versions.
func countState(counts []float64, code int) {
	if code >= 0 && code < len(counts) {
		counts[code]++
	}
}

func (g stateGauges) observe(counts []float64) {
	for code, gauge := range g {
		if gauge != nil {
			gauge.Observe(counts[code])
		}
	}
}
