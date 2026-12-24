// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"math"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) writeNode(now time.Time, n *nodeState) {
	labels := c.resourceLabels(metrix.Label{
		Key:   "k8s_node_name",
		Value: n.name,
	})
	s := &n.stats
	values := map[string]float64{
		"cpu_requests_utilization":   percentage(s.reqCPU, n.allocatableCPU),
		"cpu_requests_used":          float64(s.reqCPU),
		"cpu_limits_utilization":     percentage(s.limitCPU, n.allocatableCPU),
		"cpu_limits_used":            float64(s.limitCPU),
		"mem_requests_utilization":   percentage(s.reqMem, n.allocatableMem),
		"mem_requests_used":          float64(s.reqMem),
		"mem_limits_utilization":     percentage(s.limitMem, n.allocatableMem),
		"mem_limits_used":            float64(s.limitMem),
		"pods_utilization":           percentage(s.pods, n.allocatablePods),
		"pods_available":             float64(n.allocatablePods - s.pods),
		"pods_allocated":             float64(s.pods),
		"ready":                      0,
		"disk_pressure":              0,
		"memory_pressure":            0,
		"network_unavailable":        0,
		"pid_pressure":               0,
		"pods_readiness":             percentage(s.podsReady, s.pods),
		"pods_ready":                 float64(s.podsReady),
		"pods_unready":               float64(s.pods - s.podsReady),
		"pods_scheduled":             float64(s.podsCondPodScheduled),
		"pods_initialized":           float64(s.podsCondPodInitialized),
		"pods_containers_ready":      float64(s.podsCondContainersReady),
		"pods_pending":               float64(s.podsPhasePending),
		"pods_running":               float64(s.podsPhaseRunning),
		"pods_succeeded":             float64(s.podsPhaseSucceeded),
		"pods_failed":                float64(s.podsPhaseFailed),
		"containers":                 float64(s.containers.total),
		"containers_running":         float64(s.containers.running),
		"containers_waiting":         float64(s.containers.waiting),
		"containers_terminated":      float64(s.containers.terminated),
		"init_containers":            float64(s.initContainers.total),
		"init_containers_running":    float64(s.initContainers.running),
		"init_containers_waiting":    float64(s.initContainers.waiting),
		"init_containers_terminated": float64(s.initContainers.terminated),
		"age":                        secondsSince(now, n.creationTime),
	}
	for _, cond := range n.conditions {
		value := float64(boolInt(cond.Status == corev1.ConditionTrue))
		switch cond.Type {
		case corev1.NodeReady:
			values["ready"] = value
		case corev1.NodeDiskPressure:
			values["disk_pressure"] = value
		case corev1.NodeMemoryPressure:
			values["memory_pressure"] = value
		case corev1.NodeNetworkUnavailable:
			values["network_unavailable"] = value
		case corev1.NodePIDPressure:
			values["pid_pressure"] = value
		}
	}
	c.metrics.node.ObserveFields(values, labels)
	c.metrics.schedulability.ObserveStateSet(metrix.StateSetPoint{
		States: map[string]bool{
			"schedulable":   !n.unSchedulable,
			"unschedulable": n.unSchedulable,
		},
	}, labels)
}

func (c *Collector) writePod(now time.Time, p *podState, containers, initContainers containerCounts) {
	if p.chartLabels == (metrix.LabelSet{}) {
		p.chartLabels = c.podLabels(p, "")
	}
	labels := p.chartLabels
	c.metrics.pod.ObserveFields(map[string]float64{
		"cpu_requests_used":          float64(p.reqCPU),
		"cpu_limits_used":            float64(p.limitCPU),
		"mem_requests_used":          float64(p.reqMem),
		"mem_limits_used":            float64(p.limitMem),
		"ready":                      float64(boolInt(p.condPodReady == corev1.ConditionTrue)),
		"scheduled":                  float64(boolInt(p.condPodScheduled == corev1.ConditionTrue)),
		"initialized":                float64(boolInt(p.condPodInitialized == corev1.ConditionTrue)),
		"containers_ready":           float64(boolInt(p.condContainersReady == corev1.ConditionTrue)),
		"age":                        secondsSince(now, p.creationTime),
		"containers":                 float64(containers.total),
		"containers_running":         float64(containers.running),
		"containers_waiting":         float64(containers.waiting),
		"containers_terminated":      float64(containers.terminated),
		"init_containers":            float64(initContainers.total),
		"init_containers_running":    float64(initContainers.running),
		"init_containers_waiting":    float64(initContainers.waiting),
		"init_containers_terminated": float64(initContainers.terminated),
	}, labels)
	c.metrics.podPhase.ObserveStateSet(metrix.StateSetPoint{
		States: map[string]bool{
			"running":   p.phase == corev1.PodRunning,
			"failed":    p.phase == corev1.PodFailed,
			"succeeded": p.phase == corev1.PodSucceeded,
			"pending":   p.phase == corev1.PodPending,
		},
	}, labels)
	c.metrics.podReason.ObserveStateSet(reasonPoint(p.statusReason, podReasons), labels)
}

func (c *Collector) writeContainer(p *podState, name string, cs *containerState) {
	if cs.chartLabels == (metrix.LabelSet{}) {
		cs.chartLabels = c.podLabels(p, name)
	}
	labels := cs.chartLabels
	// Keep the absolute restart count, readiness and optional reason flags in one point.
	// The fields follow containerFields in newCollectorMetrics.
	values := make([]float64, 0, 2+len(waitingReasons)+len(terminatedReasons))
	values = append(values, float64(boolInt(cs.ready)), float64(cs.restarts))
	values = appendReason(values, cs.waitingReason, waitingReasons)
	values = appendReason(values, cs.terminatedReason, terminatedReasons)
	c.metrics.container.ObservePoint(metrix.MeasureSetPoint{
		Values: values,
	}, labels)
	c.metrics.containerState.ObserveStateSet(metrix.StateSetPoint{
		States: map[string]bool{
			"running":    cs.stateRunning,
			"waiting":    cs.stateWaiting,
			"terminated": cs.stateTerminated,
		},
	}, labels)
}

func appendReason(values []float64, reason string, known []string) []float64 {
	reason = knownReason(reason, known)
	for _, v := range known {
		values = append(values, float64(boolInt(reason == v)))
	}
	return values
}

func reasonPoint(reason string, known []string) metrix.StateSetPoint {
	if reason == "" {
		return metrix.StateSetPoint{}
	}
	return metrix.StateSetPoint{
		States: map[string]bool{knownReason(reason, known): true},
	}
}

func knownReason(reason string, known []string) string {
	if reason != "" && !slices.Contains(known, reason) {
		return "Other"
	}
	return reason
}

func (c *Collector) writeDeployment(now time.Time, d *deploymentState) {
	labels := c.resourceLabels(
		metrix.Label{
			Key:   "k8s_namespace",
			Value: d.namespace,
		},
		metrix.Label{
			Key:   "k8s_deployment_name",
			Value: d.name,
		},
	)
	values := map[string]float64{
		"available":       0,
		"progressing":     0,
		"replica_failure": 0,
		"desired":         float64(d.replicas),
		"current":         float64(d.availableReplicas),
		"ready":           float64(d.readyReplicas),
		"age":             secondsSince(now, d.creationTime),
	}
	for _, cond := range d.conditions {
		value := float64(boolInt(cond.Status == corev1.ConditionTrue))
		switch cond.Type {
		case appsv1.DeploymentAvailable:
			values["available"] = value
		case appsv1.DeploymentProgressing:
			values["progressing"] = value
		case appsv1.DeploymentReplicaFailure:
			values["replica_failure"] = value
		}
	}
	c.metrics.deployment.ObserveFields(values, labels)
}

func (c *Collector) writeCronJob(now time.Time, cj *cronJobState, s *jobStats) {
	labels := c.resourceLabels(
		metrix.Label{
			Key:   "k8s_namespace",
			Value: cj.namespace,
		},
		metrix.Label{
			Key:   "k8s_cronjob_name",
			Value: cj.name,
		},
	)
	duration := math.NaN()
	if !s.lastCompletion.IsZero() {
		duration = math.Trunc(s.lastDuration.Seconds())
	}
	c.metrics.cronJob.ObserveFields(map[string]float64{
		"completed":                float64(s.completed),
		"failed":                   float64(s.failed),
		"running":                  float64(s.running),
		"suspended":                float64(s.suspended),
		"pod_failure_policy":       float64(s.podFailurePolicy),
		"backoff_limit_exceeded":   float64(s.backoffLimitExceeded),
		"deadline_exceeded":        float64(s.deadlineExceeded),
		"last_completion_duration": duration,
		"last_completed_time_ago":  optionalSecondsSince(now, cj.lastSuccessfulTime),
		"last_schedule_time_ago":   optionalSecondsSince(now, cj.lastScheduleTime),
		"age":                      secondsSince(now, cj.creationTime),
	}, labels)
	c.metrics.lastExecution.ObserveStateSet(metrix.StateSetPoint{
		States: map[string]bool{
			"completed": s.lastSucceeded,
			"failed":    !s.lastEnd.IsZero() && !s.lastSucceeded,
		},
	}, labels)
	c.metrics.suspend.ObserveStateSet(metrix.StateSetPoint{
		States: map[string]bool{
			"enabled":   !cj.suspend,
			"suspended": cj.suspend,
		},
	}, labels)
}

func (c *Collector) writePVC(p *pvcState) {
	labels := c.resourceLabels(
		metrix.Label{
			Key:   "k8s_namespace",
			Value: p.namespace,
		},
		metrix.Label{
			Key:   "k8s_pvc_name",
			Value: p.name,
		},
	)
	// Compute the difference in bytes before converting either quantity to float64.
	c.metrics.pvc.ObserveFields(map[string]float64{
		"requested":          storageValue(p.requested, p.hasRequested),
		"capacity":           storageValue(p.capacity, p.hasCapacity),
		"capacity_shortfall": storageValue(p.capacityShortfall()),
	}, labels)
}

func storageValue(bytes int64, available bool) float64 {
	if !available {
		return math.NaN()
	}
	return float64(bytes)
}

func secondsSince(now, start time.Time) float64 { return math.Trunc(now.Sub(start).Seconds()) }

func optionalSecondsSince(now time.Time, start *time.Time) float64 {
	if start == nil {
		return math.NaN()
	}
	return secondsSince(now, *start)
}

func percentage(value, total int64) float64 {
	if total == 0 {
		return 0
	}
	return math.Trunc(float64(value) / float64(total) * 100 * 1000)
}
