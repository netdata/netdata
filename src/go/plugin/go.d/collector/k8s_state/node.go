// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type nodeState struct {
	labels    metrix.LabelSet
	createdAt time.Time

	unschedulable bool

	allocatableCPU  int64 // millicores
	allocatableMem  int64 // bytes
	allocatablePods int64

	// https://kubernetes.io/docs/reference/node/node-status/#condition
	ready              bool
	diskPressure       bool
	memoryPressure     bool
	networkUnavailable bool
	pidPressure        bool
}

func (c *Collector) newNodeState(node *corev1.Node, _ *nodeState) *nodeState {
	allocatable := node.Status.Allocatable
	s := &nodeState{
		labels: c.labels(metrix.Label{
			Key:   "k8s_node_name",
			Value: node.Name,
		}),
		createdAt:       node.CreationTimestamp.Time,
		unschedulable:   node.Spec.Unschedulable,
		allocatableCPU:  allocatable.Cpu().MilliValue(),
		allocatableMem:  allocatable.Memory().Value(),
		allocatablePods: allocatable.Pods().Value(),
	}
	for _, cond := range node.Status.Conditions {
		isTrue := cond.Status == corev1.ConditionTrue
		switch cond.Type {
		case corev1.NodeReady:
			s.ready = isTrue
		case corev1.NodeDiskPressure:
			s.diskPressure = isTrue
		case corev1.NodeMemoryPressure:
			s.memoryPressure = isTrue
		case corev1.NodeNetworkUnavailable:
			s.networkUnavailable = isTrue
		case corev1.NodePIDPressure:
			s.pidPressure = isTrue
		}
	}
	return s
}

// nodePods sums the pods of one node.
type nodePods struct {
	total int64

	resources podResources

	ready           int64
	scheduled       int64
	initialized     int64
	containersReady int64

	running   int64
	failed    int64
	succeeded int64
	pending   int64

	containers     containerCounts
	initContainers containerCounts
}

func (n *nodePods) add(p *podState) {
	n.total++

	n.resources.cpuRequests += p.resources.cpuRequests
	n.resources.cpuLimits += p.resources.cpuLimits
	n.resources.memRequests += p.resources.memRequests
	n.resources.memLimits += p.resources.memLimits

	n.ready += boolInt(p.ready)
	n.scheduled += boolInt(p.scheduled)
	n.initialized += boolInt(p.initialized)
	n.containersReady += boolInt(p.containersReady)

	switch p.phase {
	case corev1.PodRunning:
		n.running++
	case corev1.PodFailed:
		n.failed++
	case corev1.PodSucceeded:
		n.succeeded++
	case corev1.PodPending:
		n.pending++
	}

	n.containers.add(p.containerCounts)
	n.initContainers.add(p.initContainerCounts)
}
