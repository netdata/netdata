// SPDX-License-Identifier: GPL-3.0-or-later

package supervisord

// processStatus is one process of the supervisor.getAllProcessInfo result. Times are UNIX timestamps in seconds.
// http://supervisord.org/api.html#supervisor.rpcinterface.SupervisorNamespaceRPCInterface.getProcessInfo
type processStatus struct {
	name       string // process name
	group      string // process group name
	start      int    // when the process was last started, 0 if never
	stop       int    // when the process last ended, 0 if never
	now        int    // current time of the Supervisor host
	state      int    // state code
	stateName  string // state name, such as RUNNING
	exitStatus int    // exit status of the last run, 0 while it runs
}

// stateRunning is Supervisor's RUNNING state. Processes in every other state, STARTING and STOPPING included,
// count as non-running.
const stateRunning = 20

func (p processStatus) isRunning() bool { return p.state == stateRunning }

// uptime is the time since the last start of a running process, otherwise 0.
func (p processStatus) uptime() int {
	if !p.isRunning() {
		return 0
	}
	return p.now - p.start
}

// downtime is the time since a process that is not running last ended. It is 0 for a running process and for one
// that never ended.
func (p processStatus) downtime() int {
	if p.isRunning() || p.stop == 0 {
		return 0
	}
	return p.now - p.stop
}

type processCounts struct {
	running, nonRunning int
}

func (n *processCounts) add(p processStatus) {
	if p.isRunning() {
		n.running++
	} else {
		n.nonRunning++
	}
}

func countByGroup(processes []processStatus) map[string]processCounts {
	counts := make(map[string]processCounts)
	for _, p := range processes {
		group := counts[p.group]
		group.add(p)
		counts[p.group] = group
	}
	return counts
}
