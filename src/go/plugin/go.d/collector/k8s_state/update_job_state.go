// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

func (c *Collector) updateJobState(r resource) {
	if r.value() == nil {
		delete(c.state.jobs, r.source())
		return
	}

	job, err := toJob(r)
	if err != nil {
		c.Warning(err)
		return
	}

	owner := metav1.GetControllerOf(job)
	if owner == nil || owner.Kind != "CronJob" {
		return
	}
	st := &jobState{
		cronJobUID: string(owner.UID),
	}
	c.state.jobs[r.source()] = st

	if job.Status.StartTime != nil {
		st.startTime = new(job.Status.StartTime.Time)
	}
	if job.Status.CompletionTime != nil {
		st.completionTime = new(job.Status.CompletionTime.Time)
	}
	st.active = job.Status.Active
	st.conditions = job.Status.Conditions
}
