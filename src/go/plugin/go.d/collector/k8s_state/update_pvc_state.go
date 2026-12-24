// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import corev1 "k8s.io/api/core/v1"

func (c *Collector) updatePVCState(r resource) {
	if r.value() == nil {
		delete(c.state.pvcs, r.source())
		return
	}

	pvc, err := toPVC(r)
	if err != nil {
		c.Warning(err)
		return
	}

	ps, ok := c.state.pvcs[r.source()]
	if !ok {
		ps = &pvcState{}
		c.state.pvcs[r.source()] = ps

		ps.name = pvc.Name
		ps.namespace = pvc.Namespace
	}

	ps.requested, ps.hasRequested = storageBytes(pvc.Spec.Resources.Requests)
	ps.capacity, ps.hasCapacity = storageBytes(pvc.Status.Capacity)
}

// storageBytes returns the storage quantity in bytes, and false if the list has no storage quantity.
func storageBytes(rl corev1.ResourceList) (int64, bool) {
	q, ok := rl[corev1.ResourceStorage]
	return q.Value(), ok
}
