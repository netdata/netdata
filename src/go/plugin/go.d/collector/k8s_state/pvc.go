// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	corev1 "k8s.io/api/core/v1"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type pvcState struct {
	labels metrix.LabelSet

	// Storage in bytes. Nil when it is not set: a Pending PVC has no capacity yet.
	requested *int64
	capacity  *int64
}

func (c *Collector) newPVCState(pvc *corev1.PersistentVolumeClaim, _ *pvcState) *pvcState {
	return &pvcState{
		labels: c.labels(
			metrix.Label{
				Key:   "k8s_namespace",
				Value: pvc.Namespace,
			},
			metrix.Label{
				Key:   "k8s_pvc_name",
				Value: pvc.Name,
			},
		),
		requested: storageBytes(pvc.Spec.Resources.Requests),
		capacity:  storageBytes(pvc.Status.Capacity),
	}
}

func storageBytes(resources corev1.ResourceList) *int64 {
	q, ok := resources[corev1.ResourceStorage]
	if !ok {
		return nil
	}
	return new(q.Value())
}

// capacityShortfall is the part of the request that the capacity does not cover, nil when either is not set.
func (s *pvcState) capacityShortfall() *int64 {
	if s.requested == nil || s.capacity == nil {
		return nil
	}
	return new(max(*s.requested-*s.capacity, 0))
}
