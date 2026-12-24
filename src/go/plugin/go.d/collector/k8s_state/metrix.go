// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// otherReason stands for the reasons that are not in the lists below.
const otherReason = "Other"

var (
	nodeSchedulabilityStates = []string{"schedulable", "unschedulable"}
	podPhases                = []string{"running", "failed", "succeeded", "pending"}
	containerStates          = []string{"running", "waiting", "terminated"}
	cronJobExecutionStates   = []string{"completed", "failed"}
	cronJobSuspendStates     = []string{"enabled", "suspended"}

	podStatusReasons = []string{
		"Evicted",
		"NodeAffinity",
		"NodeLost",
		"Shutdown",
		"UnexpectedAdmissionError",
		otherReason,
	}
	containerWaitingReasons = []string{
		"ContainerCreating",
		"CrashLoopBackOff",
		"CreateContainerConfigError",
		"CreateContainerError",
		"ErrImagePull",
		"ImagePullBackOff",
		"InvalidImageName",
		"PodInitializing",
		otherReason,
	}
	containerTerminatedReasons = []string{
		"Completed",
		"ContainerCannotRun",
		"DeadlineExceeded",
		"Error",
		"Evicted",
		"OOMKilled",
		otherReason,
	}
)

type collectorMetrics struct {
	meter metrix.SnapshotMeter

	node               metrix.SnapshotMeasureSetGauge
	nodeSchedulability metrix.StateSetInstrument

	pod             metrix.SnapshotMeasureSetGauge
	podPhase        metrix.StateSetInstrument
	podStatusReason metrix.StateSetInstrument

	container      metrix.SnapshotMeasureSetGauge
	containerState metrix.StateSetInstrument

	deployment metrix.SnapshotMeasureSetGauge

	cronJob                    metrix.SnapshotMeasureSetGauge
	cronJobLastExecutionStatus metrix.StateSetInstrument
	cronJobSuspendStatus       metrix.StateSetInstrument

	pvc metrix.SnapshotMeasureSetGauge
}

// newCollectorMetrics declares instruments without label values: a Vec would keep a handle for every pod ever seen.
func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")

	fields := func(names ...string) metrix.InstrumentOption {
		specs := make([]metrix.MeasureFieldSpec, 0, len(names))
		for _, name := range names {
			specs = append(specs, metrix.MeasureFieldSpec{
				Name: name,
			})
		}
		return metrix.WithMeasureSetFields(specs...)
	}
	states := metrix.WithStateSetStates

	return collectorMetrics{
		meter: meter,
		node: meter.MeasureSetGauge("node", fields(
			"age",
			"cpu_requests_utilization", "cpu_requests_used", "cpu_limits_utilization", "cpu_limits_used",
			"mem_requests_utilization", "mem_requests_used", "mem_limits_utilization", "mem_limits_used",
			"pods_utilization", "pods_available", "pods_allocated",
			"ready", "disk_pressure", "memory_pressure", "network_unavailable", "pid_pressure",
			"pods_readiness", "pods_ready", "pods_unready",
			"pods_scheduled", "pods_initialized", "pods_containers_ready",
			"pods_running", "pods_failed", "pods_succeeded", "pods_pending",
			"containers", "containers_running", "containers_waiting", "containers_terminated",
			"init_containers", "init_containers_running", "init_containers_waiting", "init_containers_terminated",
		)),
		nodeSchedulability: meter.StateSet("node_schedulability_state", states(nodeSchedulabilityStates...)),

		pod: meter.MeasureSetGauge("pod", fields(
			"age",
			"cpu_requests_used", "cpu_limits_used", "mem_requests_used", "mem_limits_used",
			"ready", "scheduled", "initialized", "containers_ready",
			"containers", "containers_running", "containers_waiting", "containers_terminated",
			"init_containers", "init_containers_running", "init_containers_waiting", "init_containers_terminated",
		)),
		podPhase:        meter.StateSet("pod_phase_state", states(podPhases...)),
		podStatusReason: meter.StateSet("pod_status_reason_state", states(podStatusReasons...)),

		container:      meter.MeasureSetGauge("container", fields(containerFields()...)),
		containerState: meter.StateSet("container_state", states(containerStates...)),

		deployment: meter.MeasureSetGauge("deployment", fields(
			"age",
			"available", "progressing", "replica_failure",
			"replicas_desired", "replicas_current", "replicas_ready",
		)),

		cronJob: meter.MeasureSetGauge("cronjob", fields(
			"age",
			"jobs_completed", "jobs_failed", "jobs_running", "jobs_suspended",
			"jobs_failed_pod_failure_policy", "jobs_failed_backoff_limit_exceeded", "jobs_failed_deadline_exceeded",
			"last_completion_duration", "last_completed_time_ago", "last_schedule_time_ago",
		)),
		cronJobLastExecutionStatus: meter.StateSet("cronjob_last_execution_status", states(cronJobExecutionStates...)),
		cronJobSuspendStatus:       meter.StateSet("cronjob_suspend_status", states(cronJobSuspendStates...)),

		pvc: meter.MeasureSetGauge("pvc", fields("requested", "capacity", "capacity_shortfall")),
	}
}

// containerFields has one field per reason: a state set for each kind of reason costs more on every collection, and
// containers are the most numerous objects. writeContainer reports the values in this order.
func containerFields() []string {
	fields := []string{"ready", "restarts"}
	for _, reason := range containerWaitingReasons {
		fields = append(fields, "waiting_"+reason)
	}
	for _, reason := range containerTerminatedReasons {
		fields = append(fields, "terminated_"+reason)
	}
	return fields
}
