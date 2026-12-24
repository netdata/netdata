// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

func (c *Collector) updateNodeState(r resource) {
	if r.value() == nil {
		delete(c.state.nodes, r.source())
		return
	}

	node, err := toNode(r)
	if err != nil {
		c.Warning(err)
		return
	}

	if myNodeName != "" && node.Name != myNodeName {
		return
	}

	ns, ok := c.state.nodes[r.source()]
	if !ok {
		ns = &nodeState{}
		c.state.nodes[r.source()] = ns
		ns.name = node.Name
		ns.creationTime = node.CreationTimestamp.Time
		ns.allocatableCPU = int64(node.Status.Allocatable.Cpu().AsApproximateFloat64() * 1000)
		ns.allocatableMem = node.Status.Allocatable.Memory().Value()
		ns.allocatablePods = node.Status.Allocatable.Pods().Value()
	}

	ns.unSchedulable = node.Spec.Unschedulable
	ns.conditions = node.Status.Conditions
}
