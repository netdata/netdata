// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

func (c *Collector) updateDeploymentState(r resource) {
	if r.value() == nil {
		delete(c.state.deployments, r.source())
		return
	}

	deploy, err := toDeployment(r)
	if err != nil {
		c.Warning(err)
		return
	}

	ds, ok := c.state.deployments[r.source()]
	if !ok {
		ds = &deploymentState{}
		c.state.deployments[r.source()] = ds
		ds.name = deploy.Name
		ds.namespace = deploy.Namespace
		ds.creationTime = deploy.CreationTimestamp.Time
	}

	ds.conditions = deploy.Status.Conditions

	ds.replicas = int64(deploy.Status.Replicas)
	ds.availableReplicas = int64(deploy.Status.AvailableReplicas)
	ds.readyReplicas = int64(deploy.Status.ReadyReplicas)
}
