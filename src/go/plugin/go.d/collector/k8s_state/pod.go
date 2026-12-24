// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type podState struct {
	labels    metrix.LabelSet
	uid       types.UID
	nodeName  string // empty until the pod is scheduled
	createdAt time.Time

	resources podResources

	// https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#pod-conditions
	ready           bool
	scheduled       bool
	initialized     bool
	containersReady bool

	// https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#pod-phase
	phase        corev1.PodPhase
	statusReason string

	containers          []containerState
	containerCounts     containerCounts
	initContainerCounts containerCounts
}

type podResources struct {
	cpuRequests, cpuLimits int64 // millicores
	memRequests, memLimits int64 // bytes
}

type containerState struct {
	labels metrix.LabelSet
	name   string

	ready    bool
	restarts int64

	// https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#container-states
	running    bool
	waiting    bool
	terminated bool

	// The last known reasons: they stay when the container moves on to another state.
	waitingReason    string
	terminatedReason string
}

type containerCounts struct {
	total, running, waiting, terminated int64
}

func (c *Collector) newPodState(pod *corev1.Pod, prev *podState) *podState {
	var controller metav1.OwnerReference
	if ref := metav1.GetControllerOfNoCopy(pod); ref != nil {
		controller = *ref
	}
	// Every run of a Job has pods with new names. The runs of a CronJob are reported from its Jobs instead.
	if controller.Kind == "Job" || isIgnored(pod) {
		return nil
	}

	podLabels := []metrix.Label{
		{Key: "k8s_namespace", Value: pod.Namespace},
		{Key: "k8s_pod_name", Value: pod.Name},
		{Key: "k8s_node_name", Value: pod.Spec.NodeName},
		{Key: "k8s_qos_class", Value: strings.ToLower(string(pod.Status.QOSClass))},
		{Key: "k8s_controller_kind", Value: controller.Kind},
		{Key: "k8s_controller_name", Value: controller.Name},
	}

	s := &podState{
		labels:              c.labels(podLabels...),
		uid:                 pod.UID,
		nodeName:            pod.Spec.NodeName,
		createdAt:           pod.CreationTimestamp.Time,
		resources:           newPodResources(pod.Spec),
		phase:               pod.Status.Phase,
		statusReason:        pod.Status.Reason,
		containerCounts:     countContainers(pod.Status.ContainerStatuses),
		initContainerCounts: countContainers(pod.Status.InitContainerStatuses),
	}

	for _, cond := range pod.Status.Conditions {
		isTrue := cond.Status == corev1.ConditionTrue
		switch cond.Type {
		case corev1.PodReady:
			s.ready = isTrue
		case corev1.PodScheduled:
			s.scheduled = isTrue
		case corev1.PodInitialized:
			s.initialized = isTrue
		case corev1.ContainersReady:
			s.containersReady = isTrue
		}
	}

	for _, status := range pod.Status.ContainerStatuses {
		cntr := newContainerState(status)
		cntr.labels = c.labels(append(podLabels, metrix.Label{
			Key:   "k8s_container_name",
			Value: status.Name,
		})...)
		if prev != nil && prev.uid == pod.UID {
			cntr.keepReasons(prev.containers)
		}
		s.containers = append(s.containers, cntr)
	}

	return s
}

// isFinished reports whether all containers have stopped for good. Such a pod stays in the API until it is deleted,
// but Kubernetes no longer reserves anything for it.
func (p *podState) isFinished() bool {
	return p.phase == corev1.PodSucceeded || p.phase == corev1.PodFailed
}

func isIgnored(pod *corev1.Pod) bool {
	v := pod.Annotations["netdata.cloud/ignore"]
	return strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
}

// newPodResources returns what Kubernetes reserves for a pod. Init containers run one after the other before the
// containers start, so the pod needs the larger of the two phases. Sidecars are init containers that keep running:
// they add to every container that starts after them.
func newPodResources(spec corev1.PodSpec) podResources {
	var sidecars, initPhase podResources
	for _, cntr := range spec.InitContainers {
		running := sidecars.plus(containerResources(cntr))
		if cntr.RestartPolicy != nil && *cntr.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			sidecars = running
		}
		initPhase = initPhase.max(running)
	}

	total := sidecars
	for _, cntr := range spec.Containers {
		total = total.plus(containerResources(cntr))
	}
	return total.max(initPhase)
}

func containerResources(cntr corev1.Container) podResources {
	return podResources{
		cpuRequests: cntr.Resources.Requests.Cpu().MilliValue(),
		cpuLimits:   cntr.Resources.Limits.Cpu().MilliValue(),
		memRequests: cntr.Resources.Requests.Memory().Value(),
		memLimits:   cntr.Resources.Limits.Memory().Value(),
	}
}

func (r podResources) plus(other podResources) podResources {
	return podResources{
		cpuRequests: r.cpuRequests + other.cpuRequests,
		cpuLimits:   r.cpuLimits + other.cpuLimits,
		memRequests: r.memRequests + other.memRequests,
		memLimits:   r.memLimits + other.memLimits,
	}
}

func (r podResources) max(other podResources) podResources {
	return podResources{
		cpuRequests: max(r.cpuRequests, other.cpuRequests),
		cpuLimits:   max(r.cpuLimits, other.cpuLimits),
		memRequests: max(r.memRequests, other.memRequests),
		memLimits:   max(r.memLimits, other.memLimits),
	}
}

func newContainerState(status corev1.ContainerStatus) containerState {
	s := containerState{
		name:     status.Name,
		ready:    status.Ready,
		restarts: int64(status.RestartCount),
		running:  status.State.Running != nil,
	}
	if waiting := status.State.Waiting; waiting != nil {
		s.waiting = true
		s.waitingReason = waiting.Reason
	}
	if terminated := status.State.Terminated; terminated != nil {
		s.terminated = true
		s.terminatedReason = terminated.Reason
	}
	return s
}

// keepReasons takes over the last known reasons of the states the container is not in.
func (s *containerState) keepReasons(prev []containerState) {
	i := slices.IndexFunc(prev, func(p containerState) bool { return p.name == s.name })
	if i == -1 {
		return
	}
	if !s.waiting {
		s.waitingReason = prev[i].waitingReason
	}
	if !s.terminated {
		s.terminatedReason = prev[i].terminatedReason
	}
}

func countContainers(statuses []corev1.ContainerStatus) containerCounts {
	counts := containerCounts{
		total: int64(len(statuses)),
	}
	for _, status := range statuses {
		counts.running += boolInt(status.State.Running != nil)
		counts.waiting += boolInt(status.State.Waiting != nil)
		counts.terminated += boolInt(status.State.Terminated != nil)
	}
	return counts
}

func (c *containerCounts) add(other containerCounts) {
	c.total += other.total
	c.running += other.running
	c.waiting += other.waiting
	c.terminated += other.terminated
}
