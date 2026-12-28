// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type deploymentState struct {
	labels    metrix.LabelSet
	createdAt time.Time

	// https://kubernetes.io/docs/concepts/workloads/controllers/deployment/#deployment-status
	available      bool
	progressing    bool
	replicaFailure bool

	desiredReplicas   int64
	availableReplicas int64
	readyReplicas     int64
}

func (c *Collector) newDeploymentState(deploy *appsv1.Deployment, _ *deploymentState) *deploymentState {
	s := &deploymentState{
		labels: c.labels(
			metrix.Label{
				Key:   "k8s_namespace",
				Value: deploy.Namespace,
			},
			metrix.Label{
				Key:   "k8s_deployment_name",
				Value: deploy.Name,
			},
		),
		createdAt:         deploy.CreationTimestamp.Time,
		desiredReplicas:   1, // the default of the API
		availableReplicas: int64(deploy.Status.AvailableReplicas),
		readyReplicas:     int64(deploy.Status.ReadyReplicas),
	}
	if n := deploy.Spec.Replicas; n != nil {
		s.desiredReplicas = int64(*n)
	}
	for _, cond := range deploy.Status.Conditions {
		isTrue := cond.Status == corev1.ConditionTrue
		switch cond.Type {
		case appsv1.DeploymentAvailable:
			s.available = isTrue
		case appsv1.DeploymentProgressing:
			s.progressing = isTrue
		case appsv1.DeploymentReplicaFailure:
			s.replicaFailure = isTrue
		}
	}
	return s
}
