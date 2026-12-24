// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
)

func (c *Collector) startDiscovery() {
	c.startTime = time.Now()
	in := make(chan resource)
	c.wg.Go(func() { c.runUpdateState(in) })
	c.wg.Go(func() { c.discoverer.run(c.ctx, in) })
	c.kubeClusterID = c.getKubeClusterID()
	c.kubeClusterName = c.getKubeClusterName()
}

func (c *Collector) collectKubeState() {
	c.state.Lock()
	defer c.state.Unlock()

	now := time.Now()
	for _, node := range c.state.nodes {
		node.stats = nodeStateStats{}
	}
	for _, pod := range c.state.pods {
		// Job pods have unique names on every run. Report CronJob runs through their owner instead.
		if pod.controllerKind == "Job" {
			continue
		}

		var containers, initContainers containerCounts
		for _, cs := range pod.initContainers {
			initContainers.count(cs)
		}
		for name, cs := range pod.containers {
			containers.count(cs)
			c.writeContainer(pod, name, cs)
		}
		c.writePod(now, pod, containers, initContainers)
		if node := c.state.nodes[nodeSource(pod.nodeName)]; node != nil {
			node.stats.addPod(pod, containers, initContainers)
		}
	}
	for _, node := range c.state.nodes {
		c.writeNode(now, node)
	}
	for _, deploy := range c.state.deployments {
		c.writeDeployment(now, deploy)
	}
	c.collectCronJobs(now)
	for _, pvc := range c.state.pvcs {
		c.writePVC(pvc)
	}
}

func (s *containerCounts) count(cs *containerState) {
	s.total++
	s.running += boolInt(cs.stateRunning)
	s.waiting += boolInt(cs.stateWaiting)
	s.terminated += boolInt(cs.stateTerminated)
}

func (s *containerCounts) add(other containerCounts) {
	s.total += other.total
	s.running += other.running
	s.waiting += other.waiting
	s.terminated += other.terminated
}

func (s *nodeStateStats) addPod(ps *podState, containers, initContainers containerCounts) {
	s.pods++
	s.reqCPU += ps.reqCPU
	s.limitCPU += ps.limitCPU
	s.reqMem += ps.reqMem
	s.limitMem += ps.limitMem
	s.podsReady += boolInt(ps.condPodReady == corev1.ConditionTrue)
	s.podsCondPodScheduled += boolInt(ps.condPodScheduled == corev1.ConditionTrue)
	s.podsCondPodInitialized += boolInt(ps.condPodInitialized == corev1.ConditionTrue)
	s.podsCondContainersReady += boolInt(ps.condContainersReady == corev1.ConditionTrue)
	s.podsPhasePending += boolInt(ps.phase == corev1.PodPending)
	s.podsPhaseRunning += boolInt(ps.phase == corev1.PodRunning)
	s.podsPhaseSucceeded += boolInt(ps.phase == corev1.PodSucceeded)
	s.podsPhaseFailed += boolInt(ps.phase == corev1.PodFailed)
	s.containers.add(containers)
	s.initContainers.add(initContainers)
}

type jobStats struct {
	running, completed, failed, suspended                    int64
	podFailurePolicy, backoffLimitExceeded, deadlineExceeded int64
	lastEnd, lastCompletion                                  time.Time
	lastSucceeded                                            bool
	lastDuration                                             time.Duration
}

func (c *Collector) collectCronJobs(now time.Time) {
	// Match jobs once by owner UID, including when a CronJob name has been reused.
	byOwner := make(map[string]*jobStats, len(c.state.cronJobs))
	for _, job := range c.state.jobs {
		if job.startTime == nil {
			continue
		}
		stats := byOwner[job.cronJobUID]
		if stats == nil {
			stats = &jobStats{}
			byOwner[job.cronJobUID] = stats
		}
		stats.add(job)
	}
	for _, cj := range c.state.cronJobs {
		stats := byOwner[cj.uid]
		if stats == nil {
			stats = &jobStats{}
		}
		c.writeCronJob(now, cj, stats)
	}
}

func (s *jobStats) add(job *jobState) {
	if job.active > 0 {
		s.running++
		return
	}
	for _, cond := range job.conditions {
		if cond.Status != corev1.ConditionTrue {
			continue
		}
		switch cond.Type {
		case batchv1.JobComplete:
			s.completed++
			if job.completionTime == nil {
				continue
			}
			end := *job.completionTime
			if end.After(s.lastEnd) {
				s.lastEnd = end
				s.lastSucceeded = true
			}
			if end.After(s.lastCompletion) {
				s.lastCompletion = end
				s.lastDuration = end.Sub(*job.startTime)
			}
		case batchv1.JobFailed:
			s.failed++
			switch cond.Reason {
			case batchv1.JobReasonPodFailurePolicy:
				s.podFailurePolicy++
			case batchv1.JobReasonBackoffLimitExceeded:
				s.backoffLimitExceeded++
			case batchv1.JobReasonDeadlineExceeded:
				s.deadlineExceeded++
			}
			if end := cond.LastTransitionTime.Time; end.After(s.lastEnd) {
				s.lastEnd = end
				s.lastSucceeded = false
			}
		case batchv1.JobSuspended:
			s.suspended++
		}
	}
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
