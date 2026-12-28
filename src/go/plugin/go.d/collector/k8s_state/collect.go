// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"time"

	"k8s.io/apimachinery/pkg/types"
)

func (c *Collector) collectClusterState() {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	if !c.state.complete {
		return
	}

	now := time.Now()
	c.collectNodesAndPods(now)
	for _, deploy := range c.state.deployments {
		c.metrics.writeDeployment(deploy, now)
	}
	c.collectCronJobs(now)
	for _, pvc := range c.state.pvcs {
		c.metrics.writePVC(pvc)
	}
}

func (c *Collector) collectNodesAndPods(now time.Time) {
	podsByNode := make(map[string]*nodePods, len(c.state.nodes))
	for name := range c.state.nodes {
		podsByNode[name.Name] = &nodePods{}
	}
	for _, pod := range c.state.pods {
		c.metrics.writePod(pod, now)
		if pods, ok := podsByNode[pod.nodeName]; ok {
			pods.add(pod)
		}
	}
	for name, node := range c.state.nodes {
		c.metrics.writeNode(node, podsByNode[name.Name], now)
	}
}

func (c *Collector) collectCronJobs(now time.Time) {
	// Jobs are matched by the UID of their owner: a CronJob can be deleted and created again under the same name.
	runsByUID := make(map[types.UID]*cronJobRuns, len(c.state.cronJobs))
	for _, cj := range c.state.cronJobs {
		runsByUID[cj.uid] = &cronJobRuns{}
	}
	for _, job := range c.state.jobs {
		if runs, ok := runsByUID[job.cronJobUID]; ok {
			runs.add(job)
		}
	}
	for _, cj := range c.state.cronJobs {
		c.metrics.writeCronJob(cj, runsByUID[cj.uid], now)
	}
}
