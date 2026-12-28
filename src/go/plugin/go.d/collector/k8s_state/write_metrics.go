// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"math"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// precision keeps three decimal places of a percentage. The chart template divides by the same value.
const precision = 1000

func (m *collectorMetrics) writeNode(node *nodeState, pods *nodePods, now time.Time) {
	used := pods.resources

	m.node.ObserveFields(map[string]float64{
		"age": secondsSince(now, node.createdAt),

		"cpu_requests_utilization": percentage(used.cpuRequests, node.allocatableCPU),
		"cpu_requests_used":        float64(used.cpuRequests),
		"cpu_limits_utilization":   percentage(used.cpuLimits, node.allocatableCPU),
		"cpu_limits_used":          float64(used.cpuLimits),
		"mem_requests_utilization": percentage(used.memRequests, node.allocatableMem),
		"mem_requests_used":        float64(used.memRequests),
		"mem_limits_utilization":   percentage(used.memLimits, node.allocatableMem),
		"mem_limits_used":          float64(used.memLimits),
		"pods_utilization":         percentage(pods.allocated, node.allocatablePods),
		"pods_available":           float64(node.allocatablePods - pods.allocated),
		"pods_allocated":           float64(pods.allocated),

		"ready":               boolFloat(node.ready),
		"disk_pressure":       boolFloat(node.diskPressure),
		"memory_pressure":     boolFloat(node.memoryPressure),
		"network_unavailable": boolFloat(node.networkUnavailable),
		"pid_pressure":        boolFloat(node.pidPressure),

		"pods_readiness":        percentage(pods.ready, pods.total),
		"pods_ready":            float64(pods.ready),
		"pods_unready":          float64(pods.total - pods.ready),
		"pods_scheduled":        float64(pods.scheduled),
		"pods_initialized":      float64(pods.initialized),
		"pods_containers_ready": float64(pods.containersReady),

		"pods_running":   float64(pods.running),
		"pods_failed":    float64(pods.failed),
		"pods_succeeded": float64(pods.succeeded),
		"pods_pending":   float64(pods.pending),

		"containers":                 float64(pods.containers.total),
		"containers_running":         float64(pods.containers.running),
		"containers_waiting":         float64(pods.containers.waiting),
		"containers_terminated":      float64(pods.containers.terminated),
		"init_containers":            float64(pods.initContainers.total),
		"init_containers_running":    float64(pods.initContainers.running),
		"init_containers_waiting":    float64(pods.initContainers.waiting),
		"init_containers_terminated": float64(pods.initContainers.terminated),
	}, node.labels)

	m.nodeSchedulability.ObserveStateSet(statePoint(map[string]bool{
		"schedulable":   !node.unschedulable,
		"unschedulable": node.unschedulable,
	}), node.labels)
}

func (m *collectorMetrics) writePod(pod *podState, now time.Time) {
	m.pod.ObserveFields(map[string]float64{
		"age": secondsSince(now, pod.createdAt),

		"cpu_requests_used": float64(pod.resources.cpuRequests),
		"cpu_limits_used":   float64(pod.resources.cpuLimits),
		"mem_requests_used": float64(pod.resources.memRequests),
		"mem_limits_used":   float64(pod.resources.memLimits),

		"ready":            boolFloat(pod.ready),
		"scheduled":        boolFloat(pod.scheduled),
		"initialized":      boolFloat(pod.initialized),
		"containers_ready": boolFloat(pod.containersReady),

		"containers":                 float64(pod.containerCounts.total),
		"containers_running":         float64(pod.containerCounts.running),
		"containers_waiting":         float64(pod.containerCounts.waiting),
		"containers_terminated":      float64(pod.containerCounts.terminated),
		"init_containers":            float64(pod.initContainerCounts.total),
		"init_containers_running":    float64(pod.initContainerCounts.running),
		"init_containers_waiting":    float64(pod.initContainerCounts.waiting),
		"init_containers_terminated": float64(pod.initContainerCounts.terminated),
	}, pod.labels)

	m.podPhase.ObserveStateSet(statePoint(map[string]bool{
		"running":   pod.phase == corev1.PodRunning,
		"failed":    pod.phase == corev1.PodFailed,
		"succeeded": pod.phase == corev1.PodSucceeded,
		"pending":   pod.phase == corev1.PodPending,
	}), pod.labels)
	m.podStatusReason.ObserveStateSet(reasonPoint(pod.statusReason, podStatusReasons), pod.labels)

	for i := range pod.containers {
		m.writeContainer(&pod.containers[i])
	}
}

func (m *collectorMetrics) writeContainer(cntr *containerState) {
	// The order is the order of containerFields.
	values := make([]float64, 0, 2+len(containerWaitingReasons)+len(containerTerminatedReasons))
	values = append(values, boolFloat(cntr.ready), float64(cntr.restarts))
	values = appendReason(values, cntr.waitingReason, containerWaitingReasons)
	values = appendReason(values, cntr.terminatedReason, containerTerminatedReasons)
	m.container.ObservePoint(metrix.MeasureSetPoint{
		Values: values,
	}, cntr.labels)

	m.containerState.ObserveStateSet(statePoint(map[string]bool{
		"running":    cntr.running,
		"waiting":    cntr.waiting,
		"terminated": cntr.terminated,
	}), cntr.labels)
}

func (m *collectorMetrics) writeDeployment(deploy *deploymentState, now time.Time) {
	m.deployment.ObserveFields(map[string]float64{
		"age": secondsSince(now, deploy.createdAt),

		"available":       boolFloat(deploy.available),
		"progressing":     boolFloat(deploy.progressing),
		"replica_failure": boolFloat(deploy.replicaFailure),

		"replicas_desired": float64(deploy.desiredReplicas),
		"replicas_current": float64(deploy.availableReplicas),
		"replicas_ready":   float64(deploy.readyReplicas),
	}, deploy.labels)
}

func (m *collectorMetrics) writeCronJob(cj *cronJobState, runs *cronJobRuns, now time.Time) {
	lastCompletionDuration := math.NaN()
	if !runs.lastCompletedAt.IsZero() {
		lastCompletionDuration = runs.lastCompletionDuration.Seconds()
	}

	m.cronJob.ObserveFields(map[string]float64{
		"age": secondsSince(now, cj.createdAt),

		"jobs_completed": float64(runs.completed),
		"jobs_failed":    float64(runs.failed),
		"jobs_running":   float64(runs.running),
		"jobs_suspended": float64(runs.suspended),

		"jobs_failed_pod_failure_policy":     float64(runs.podFailurePolicy),
		"jobs_failed_backoff_limit_exceeded": float64(runs.backoffLimitExceeded),
		"jobs_failed_deadline_exceeded":      float64(runs.deadlineExceeded),

		"last_completion_duration": lastCompletionDuration,
		"last_completed_time_ago":  secondsSince(now, cj.lastSucceededAt),
		"last_schedule_time_ago":   secondsSince(now, cj.lastScheduledAt),
	}, cj.labels)

	hasEnded := !runs.lastEndedAt.IsZero()
	m.cronJobLastExecutionStatus.ObserveStateSet(statePoint(map[string]bool{
		"completed": hasEnded && runs.lastSucceeded,
		"failed":    hasEnded && !runs.lastSucceeded,
	}), cj.labels)
	m.cronJobSuspendStatus.ObserveStateSet(statePoint(map[string]bool{
		"enabled":   !cj.suspended,
		"suspended": cj.suspended,
	}), cj.labels)
}

func (m *collectorMetrics) writePVC(pvc *pvcState) {
	m.pvc.ObserveFields(map[string]float64{
		"requested":          bytesOrGap(pvc.requested),
		"capacity":           bytesOrGap(pvc.capacity),
		"capacity_shortfall": bytesOrGap(pvc.capacityShortfall()),
	}, pvc.labels)
}

func statePoint(states map[string]bool) metrix.StateSetPoint {
	return metrix.StateSetPoint{
		States: states,
	}
}

// reasonPoint has no active state without a reason.
func reasonPoint(reason string, known []string) metrix.StateSetPoint {
	if reason == "" {
		return metrix.StateSetPoint{}
	}
	return statePoint(map[string]bool{knownReason(reason, known): true})
}

// appendReason adds a value for every known reason: 1 for the given reason and 0 for the others.
func appendReason(values []float64, reason string, known []string) []float64 {
	reason = knownReason(reason, known)
	for _, r := range known {
		values = append(values, boolFloat(r == reason))
	}
	return values
}

func knownReason(reason string, known []string) string {
	if reason == "" || slices.Contains(known, reason) {
		return reason
	}
	return otherReason
}

func bytesOrGap(n *int64) float64 {
	if n == nil {
		return math.NaN()
	}
	return float64(*n)
}

// secondsSince returns a gap for a time that is not set.
func secondsSince(now, t time.Time) float64 {
	if t.IsZero() {
		return math.NaN()
	}
	return now.Sub(t).Seconds()
}

func percentage(value, total int64) float64 {
	if total == 0 {
		return 0
	}
	return float64(value) / float64(total) * 100 * precision
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func boolFloat(b bool) float64 { return float64(boolInt(b)) }
