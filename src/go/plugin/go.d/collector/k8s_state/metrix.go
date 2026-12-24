// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

var (
	podReasons     = []string{"Evicted", "NodeAffinity", "NodeLost", "Shutdown", "UnexpectedAdmissionError", "Other"}
	waitingReasons = []string{
		"ContainerCreating",
		"CrashLoopBackOff",
		"CreateContainerConfigError",
		"CreateContainerError",
		"ErrImagePull",
		"ImagePullBackOff",
		"InvalidImageName",
		"PodInitializing",
		"Other",
	}
	terminatedReasons = []string{
		"Completed",
		"ContainerCannotRun",
		"DeadlineExceeded",
		"Error",
		"Evicted",
		"OOMKilled",
		"Other",
	}
)

type collectorMetrics struct {
	meter                                          metrix.SnapshotMeter
	node, pod, container, deployment, cronJob, pvc metrix.SnapshotMeasureSetGauge
	schedulability, podPhase, podReason            metrix.StateSetInstrument
	containerState                                 metrix.StateSetInstrument
	lastExecution, suspend                         metrix.StateSetInstrument
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")

	// Each resource writes a complete snapshot. Direct label sets avoid retaining a Vec
	// handle for every pod and container ever seen.
	measurements := func(name string, fields ...string) metrix.SnapshotMeasureSetGauge {
		specs := make([]metrix.MeasureFieldSpec, len(fields))
		for i, field := range fields {
			specs[i].Name = field
		}
		return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...))
	}
	// A phase or reason can have no active state (for example a pod in phase Unknown).
	states := func(name string, names ...string) metrix.StateSetInstrument {
		return meter.StateSet(name, metrix.WithStateSetStates(names...))
	}
	containerFields := []string{"ready", "restarts"}
	for _, reason := range waitingReasons {
		containerFields = append(containerFields, "waiting_"+reason)
	}
	for _, reason := range terminatedReasons {
		containerFields = append(containerFields, "terminated_"+reason)
	}
	return collectorMetrics{
		meter: meter,
		node: measurements(
			"node",
			"cpu_requests_utilization",
			"cpu_requests_used",
			"cpu_limits_utilization",
			"cpu_limits_used",
			"mem_requests_utilization",
			"mem_requests_used",
			"mem_limits_utilization",
			"mem_limits_used",
			"pods_utilization",
			"pods_available",
			"pods_allocated",
			"ready",
			"disk_pressure",
			"memory_pressure",
			"network_unavailable",
			"pid_pressure",
			"pods_readiness",
			"pods_ready",
			"pods_unready",
			"pods_scheduled",
			"pods_initialized",
			"pods_containers_ready",
			"pods_running",
			"pods_failed",
			"pods_succeeded",
			"pods_pending",
			"containers",
			"init_containers",
			"containers_running",
			"containers_waiting",
			"containers_terminated",
			"init_containers_running",
			"init_containers_waiting",
			"init_containers_terminated",
			"age",
		),
		schedulability: meter.StateSet(
			"node_schedulability_state",
			metrix.WithStateSetStates("schedulable", "unschedulable"),
			metrix.WithStateSetMode(metrix.ModeEnum),
		),
		pod: measurements("pod", "cpu_requests_used", "cpu_limits_used", "mem_requests_used", "mem_limits_used",
			"ready", "scheduled", "initialized", "containers_ready", "age", "containers", "init_containers",
			"containers_running", "containers_waiting", "containers_terminated",
			"init_containers_running", "init_containers_waiting", "init_containers_terminated"),
		podPhase:       states("pod_phase_state", "running", "failed", "succeeded", "pending"),
		podReason:      states("pod_reason_state", podReasons...),
		container:      measurements("container", containerFields...),
		containerState: states("container_state", "running", "waiting", "terminated"),

		deployment: measurements(
			"deployment",
			"available",
			"replica_failure",
			"progressing",
			"desired",
			"current",
			"ready",
			"age",
		),
		cronJob: measurements("cronjob", "completed", "failed", "running", "suspended",
			"pod_failure_policy", "backoff_limit_exceeded", "deadline_exceeded",
			"last_completion_duration", "last_completed_time_ago", "last_schedule_time_ago", "age"),
		lastExecution: states("cronjob_last_execution_status", "completed", "failed"),
		suspend: meter.StateSet(
			"cronjob_suspend_status",
			metrix.WithStateSetStates("enabled", "suspended"),
			metrix.WithStateSetMode(metrix.ModeEnum),
		),
		pvc: measurements("pvc", "requested", "capacity", "capacity_shortfall"),
	}
}
