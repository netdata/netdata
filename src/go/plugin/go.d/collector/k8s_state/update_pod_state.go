// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) updatePodState(r resource) {
	if r.value() == nil {
		delete(c.state.pods, r.source())
		return
	}

	pod, err := toPod(r)
	if err != nil {
		c.Warning(err)
		return
	}

	ps, ok := c.state.pods[r.source()]
	if !ok {
		ps = &podState{
			containers:     make(map[string]*containerState),
			initContainers: make(map[string]*containerState),
		}
		c.state.pods[r.source()] = ps
		ps.name = pod.Name
		ps.nodeName = pod.Spec.NodeName
		ps.namespace = pod.Namespace
		ps.creationTime = pod.CreationTimestamp.Time
		ps.qosClass = strings.ToLower(string(pod.Status.QOSClass))

		for _, ref := range pod.OwnerReferences {
			if ref.Controller != nil && *ref.Controller {
				ps.controllerKind = ref.Kind
				ps.controllerName = ref.Name
			}
		}
		var res struct{ rCPU, lCPU, rMem, lMem, irCPU, ilCPU, irMem, ilMem int64 }
		for _, cntr := range pod.Spec.Containers {
			res.rCPU += int64(cntr.Resources.Requests.Cpu().AsApproximateFloat64() * 1000)
			res.lCPU += int64(cntr.Resources.Limits.Cpu().AsApproximateFloat64() * 1000)
			res.rMem += cntr.Resources.Requests.Memory().Value()
			res.lMem += cntr.Resources.Limits.Memory().Value()
		}
		for _, cntr := range pod.Spec.InitContainers {
			res.irCPU += int64(cntr.Resources.Requests.Cpu().AsApproximateFloat64() * 1000)
			res.ilCPU += int64(cntr.Resources.Limits.Cpu().AsApproximateFloat64() * 1000)
			res.irMem += cntr.Resources.Requests.Memory().Value()
			res.ilMem += cntr.Resources.Limits.Memory().Value()
		}
		ps.reqCPU = max(res.rCPU, res.irCPU)
		ps.limitCPU = max(res.lCPU, res.ilCPU)
		ps.reqMem = max(res.rMem, res.irMem)
		ps.limitMem = max(res.lMem, res.ilMem)
	}
	if ps.nodeName == "" && pod.Spec.NodeName != "" {
		ps.nodeName = pod.Spec.NodeName
		// A scheduled pod keeps the same chart IDs but its promoted node label changes.
		ps.chartLabels = metrix.LabelSet{}
		for _, cs := range ps.containers {
			cs.chartLabels = metrix.LabelSet{}
		}
	}

	for _, c := range pod.Status.Conditions {
		switch c.Type {
		case corev1.ContainersReady:
			ps.condContainersReady = c.Status
		case corev1.PodInitialized:
			ps.condPodInitialized = c.Status
		case corev1.PodReady:
			ps.condPodReady = c.Status
		case corev1.PodScheduled:
			ps.condPodScheduled = c.Status
		}
	}

	ps.phase = pod.Status.Phase
	ps.statusReason = pod.Status.Reason

	updateContainers(ps.containers, pod.Status.ContainerStatuses)
	updateContainers(ps.initContainers, pod.Status.InitContainerStatuses)
}

func updateContainers(containers map[string]*containerState, statuses []corev1.ContainerStatus) {
	for _, cntr := range statuses {
		cs := containers[cntr.Name]
		if cs == nil {
			cs = &containerState{}
			containers[cntr.Name] = cs
		}
		cs.ready = cntr.Ready
		cs.restarts = int64(cntr.RestartCount)
		cs.stateRunning = cntr.State.Running != nil
		cs.stateWaiting = cntr.State.Waiting != nil
		cs.stateTerminated = cntr.State.Terminated != nil

		if cntr.State.Waiting != nil {
			cs.waitingReason = cntr.State.Waiting.Reason
		}
		if cntr.State.Terminated != nil {
			cs.terminatedReason = cntr.State.Terminated.Reason
		}
	}
}
