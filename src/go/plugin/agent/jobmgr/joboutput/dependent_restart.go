// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"context"
	"errors"
	"sync"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// DependentStop records whether the acknowledged command quiesced an
// enabled job. Only stopped jobs are resumed after the dependency change.
type DependentStop struct {
	mu      sync.Mutex
	stopped bool
}

func (ds *DependentStop) Stopped() (bool, error) {
	if ds == nil {
		return false, errors.New("job output: nil dependent stop")
	}
	ds.mu.Lock()
	defer ds.mu.Unlock()
	return ds.stopped, nil
}

func (ds *DependentStop) markStopped() {
	ds.mu.Lock()
	ds.stopped = true
	ds.mu.Unlock()
}

// DependentStart resumes the exact paused activation generation. Runtime
// outcomes are published later by the accepted activation owner.
type DependentStart struct {
	resume func()
	once   sync.Once
}

func (ds *DependentStart) Err() error {
	if ds == nil {
		return errors.New("job output: nil dependent start")
	}
	return nil
}

// RetainPending releases the same paused intent if a child deadline prevented
// the short resume transaction from applying. Revoked generations stay revoked.
func (ds *DependentStart) RetainPending() {
	if ds != nil && ds.resume != nil {
		ds.once.Do(ds.resume)
	}
}

// PlanDependentStop stops an enabled job before a resource it depends on
// changes. The installed runtime is removed, the job stays enabled and
// Accepted, and its activation is retained for PlanDependentStart: the caller
// owns the resumption.
func (dcjc *DynCfgJobController) PlanDependentStop(id string) (jobmgr.WorkPlan, *DependentStop, error) {
	if dcjc == nil || id == "" {
		return jobmgr.WorkPlan{}, nil, errors.New("job output: invalid dependent stop")
	}
	state := &DependentStop{}
	return jobmgr.WorkPlan{
		Claims:     []string{DynCfgJobGraphClaim},
		NoResponse: true,
		Transaction: &jobmgr.ResourceTransactionPlan{
			ID: id,
			Prepare: func(ctx context.Context, current lifecycle.ReadyResource, scope lifecycle.ResourceTransactionScope, permit lifecycle.LongLivedPermit) (lifecycle.PreparedResourceTransaction, error) {
				if permit.Valid() || scope.ID != id {
					return nil, errors.New("job output: invalid dependent stop scope")
				}
				record, exists := dcjc.graph.Lookup(id)
				if err := validateGraphResourcePair(record, exists, current, scope); err != nil {
					return nil, err
				}
				if !exists || record.Status != dyncfg.StatusRunning.String() &&
					(record.Status != dyncfg.StatusAccepted.String() || current == nil && !dcjc.ActivationEnabled(id)) {
					return dcjc.noop(scope, current, permit, noResponseResult())
				}
				return dcjc.prepareDependentStop(ctx, record, current, scope, permit, true, state.markStopped)
			},
		},
	}, state, nil
}

// prepareDependentStop removes the installed runtime and keeps the job enabled
// and Accepted. With retain, the activation is retained for a caller-owned
// resumption; otherwise accepted activation is re-armed in the same
// transaction.
func (dcjc *DynCfgJobController) prepareDependentStop(
	ctx context.Context,
	record dyncfg.GraphRecord,
	current lifecycle.ReadyResource,
	scope lifecycle.ResourceTransactionScope,
	permit lifecycle.LongLivedPermit,
	retain bool,
	afterApply func(),
) (lifecycle.PreparedResourceTransaction, error) {
	config, err := graphRecordConfig(record)
	if err != nil {
		return nil, err
	}
	delta, err := dcjc.candidates.prepareDependentStop(config, dcjc.scheduler.retries.now())
	if err != nil {
		return nil, err
	}
	postimage := graphConfig(record, dyncfg.StatusAccepted)
	reply := internalReply()
	reply.candidate = delta
	if retain {
		reply.retainedCandidate = true // The caller's resume owns permission to release this work.
		pause := &restartPause{identity: scope.Current}
		if before := delta.before; before != nil && before.Active != nil && before.Binding != nil &&
			before.Active.Token.Candidate == before.Binding.Key {
			pause.work = before.Active.Token
		}
		reply.restart.pause = pause
	}
	// A job that waits for ownership keeps waiting, so its frame restates the wait even if its activation is not parked.
	return dcjc.prepareMutationAfterApply(
		ctx, scope, current, nil, permit, resourceRemovalDisposition(current), &postimage,
		reply, dcjc.configRestatementCleanup(scope.ID, dyncfg.StatusAccepted), afterApply,
	)
}

// PlanDependentStart resumes the activation a PlanDependentStop retained.
func (dcjc *DynCfgJobController) PlanDependentStart(id string) (jobmgr.WorkPlan, *DependentStart, error) {
	if dcjc == nil || id == "" {
		return jobmgr.WorkPlan{}, nil, errors.New("job output: invalid dependent start")
	}
	state := &DependentStart{}
	var token candidateWorkToken
	if record := dcjc.candidates.view(id); record != nil && record.Active != nil {
		token = record.Active.Token
	}
	state.resume = func() { dcjc.retainCandidateResume(id, token) }
	// The enclosing composite command retains the graph claim across stop,
	// dependency change and resume. No collector construction or startup runs
	// in this child.
	return jobmgr.WorkPlan{
		Claims:     []string{DynCfgJobGraphClaim},
		NoResponse: true,
		Transaction: &jobmgr.ResourceTransactionPlan{
			ID: id,
			Prepare: func(ctx context.Context, current lifecycle.ReadyResource, scope lifecycle.ResourceTransactionScope, permit lifecycle.LongLivedPermit) (lifecycle.PreparedResourceTransaction, error) {
				if permit.Valid() || scope.ID != id {
					return nil, errors.New("job output: invalid dependent start scope")
				}
				record, exists := dcjc.graph.Lookup(id)
				if err := validateGraphResourcePair(record, exists, current, scope); err != nil {
					return nil, err
				}
				if !exists || record.Status != dyncfg.StatusAccepted.String() || current != nil ||
					!dcjc.ActivationEnabled(id) {
					return dcjc.noop(scope, current, permit, noResponseResult())
				}
				delta, err := dcjc.candidates.prepareResume(id, token, dcjc.scheduler.retries.now())
				if err != nil {
					return nil, err
				}
				return dcjc.prepareCandidateDecision(ctx, scope, nil, permit, delta)
			},
		},
	}, state, nil
}
