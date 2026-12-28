// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type cronJobState struct {
	labels    metrix.LabelSet
	uid       types.UID
	createdAt time.Time

	suspended bool

	// Zero until the first schedule and the first success.
	lastScheduledAt time.Time
	lastSucceededAt time.Time
}

func (c *Collector) newCronJobState(cj *batchv1.CronJob, _ *cronJobState) *cronJobState {
	return &cronJobState{
		labels: c.labels(
			metrix.Label{
				Key:   "k8s_namespace",
				Value: cj.Namespace,
			},
			metrix.Label{
				Key:   "k8s_cronjob_name",
				Value: cj.Name,
			},
		),
		uid:             cj.UID,
		createdAt:       cj.CreationTimestamp.Time,
		suspended:       cj.Spec.Suspend != nil && *cj.Spec.Suspend,
		lastScheduledAt: timeOf(cj.Status.LastScheduleTime),
		lastSucceededAt: timeOf(cj.Status.LastSuccessfulTime),
	}
}

// jobState is a Job that a CronJob has created. Other Jobs are not reported.
type jobState struct {
	uid        types.UID
	cronJobUID types.UID

	startedAt   time.Time
	completedAt time.Time

	active     bool
	conditions []batchv1.JobCondition
}

func newJobState(job *batchv1.Job, prev *jobState) *jobState {
	owner := metav1.GetControllerOfNoCopy(job)
	if owner == nil || owner.Kind != "CronJob" {
		return nil
	}
	s := &jobState{
		uid:         job.UID,
		cronJobUID:  owner.UID,
		startedAt:   timeOf(job.Status.StartTime),
		completedAt: timeOf(job.Status.CompletionTime),
		active:      job.Status.Active > 0,
		conditions:  job.Status.Conditions,
	}
	// Suspending a Job clears its start time, but the run has still started.
	if s.startedAt.IsZero() && prev != nil && prev.uid == s.uid {
		s.startedAt = prev.startedAt
	}
	return s
}

// cronJobRuns summarizes the Jobs of one CronJob that the cluster still keeps.
type cronJobRuns struct {
	running, completed, failed, suspended int64

	podFailurePolicy, backoffLimitExceeded, deadlineExceeded int64

	// The last run is the latest one to complete or fail. Zero when no run has ended.
	lastEndedAt   time.Time
	lastSucceeded bool

	lastCompletedAt        time.Time
	lastCompletionDuration time.Duration
}

func (r *cronJobRuns) add(job *jobState) {
	if job.startedAt.IsZero() {
		return
	}
	if job.active {
		r.running++
		return
	}
	for _, cond := range job.conditions {
		if cond.Status != corev1.ConditionTrue {
			continue
		}
		switch cond.Type {
		case batchv1.JobComplete:
			r.addCompleted(job)
		case batchv1.JobFailed:
			r.addFailed(cond)
		case batchv1.JobSuspended:
			r.suspended++
		}
	}
}

func (r *cronJobRuns) addCompleted(job *jobState) {
	r.completed++
	if job.completedAt.After(r.lastEndedAt) {
		r.lastEndedAt = job.completedAt
		r.lastSucceeded = true
	}
	if job.completedAt.After(r.lastCompletedAt) {
		r.lastCompletedAt = job.completedAt
		r.lastCompletionDuration = job.completedAt.Sub(job.startedAt)
	}
}

func (r *cronJobRuns) addFailed(cond batchv1.JobCondition) {
	r.failed++
	switch cond.Reason {
	case batchv1.JobReasonPodFailurePolicy:
		r.podFailurePolicy++
	case batchv1.JobReasonBackoffLimitExceeded:
		r.backoffLimitExceeded++
	case batchv1.JobReasonDeadlineExceeded:
		r.deadlineExceeded++
	}
	if endedAt := cond.LastTransitionTime.Time; endedAt.After(r.lastEndedAt) {
		r.lastEndedAt = endedAt
		r.lastSucceeded = false
	}
}
