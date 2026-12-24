// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	_ "embed"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

//go:embed charts.yaml
var chartTemplate string

// Only stable resource names identify chart instances. In particular, scheduling a
// pod updates its node label on both pod and container charts without replacing them.
func (c *Collector) resourceLabels(labels ...metrix.Label) metrix.LabelSet {
	return c.metrics.meter.LabelSet(append(labels,
		metrix.Label{
			Key:   "k8s_cluster_id",
			Value: c.kubeClusterID,
		},
		metrix.Label{
			Key:   "k8s_cluster_name",
			Value: c.kubeClusterName,
		},
	)...)
}

func (c *Collector) podLabels(ps *podState, container string) metrix.LabelSet {
	labels := []metrix.Label{
		{Key: "k8s_namespace", Value: ps.namespace},
		{Key: "k8s_pod_name", Value: ps.name},
		{Key: "k8s_node_name", Value: ps.nodeName},
		{Key: "k8s_qos_class", Value: ps.qosClass},
		{Key: "k8s_controller_kind", Value: ps.controllerKind},
		{Key: "k8s_controller_name", Value: ps.controllerName},
	}
	if container != "" {
		labels = append(labels, metrix.Label{
			Key:   "k8s_container_name",
			Value: container,
		})
	}
	return c.resourceLabels(labels...)
}
