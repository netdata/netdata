// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// OwnershipDependencyKind is the activation dependency kind of a job shared
// for high availability. Its name is the job ID: a shared job waits on it
// until its member collects the job's unit.
const OwnershipDependencyKind = "ownership"

// OwnershipGate decides whether a job shared for high availability collects.
//
// Ownership is only an activation dependency: a shared job installs a
// runtime only after the installing transaction read a collect decision, and
// every way back to collecting is the activation wake. Keys are job IDs.
//
// The gate holds a job's registration exactly while the job's record has a
// claim: the candidate commit hook reconciles it with the claim nextClaim
// derived. Reconcile, Wait, Installed and Stopped run on the kernel, in the
// apply of the transaction that commits the outcome. Collects and Granted may
// run on any goroutine. Only Decide, the read made while preparing the
// installing transaction, decides; it runs on the job's lane, so a later
// change is handled by a check queued behind it on the same lane. Every other
// read is a hint.
type OwnershipGate interface {
	// Collects reports whether the job holds unit and its member collects
	// it now. A job not registered with unit does not collect.
	Collects(id string, unit ownershipunit.Unit) bool
	// Decide is Collects for the deciding read.
	Decide(id string, unit ownershipunit.Unit) bool
	// Wait reports whether a job whose standby wait committed collects now.
	Wait(id string, unit ownershipunit.Unit) bool
	// Granted reports the decision of the job's registered unit.
	Granted(id string) (collect, registered bool)
	// Installed records that a runtime of the registered job is installed.
	Installed(id string)
	// Stopped records that the job's runtime is no longer installed.
	Stopped(id string)
	// Claim returns the job's registration: its unit, its claimant and
	// whether it is dormant.
	Claim(id string) (unit ownershipunit.Unit, claimant string, dormant, ok bool)
	// Reconcile makes the job's registration hold unit for claimant. A held
	// claim registers or moves the unit; a dormant one only keeps an existing
	// registration of the unit until the gate's deadline for it.
	Reconcile(id string, unit ownershipunit.Unit, claimant string, dormant bool)
	// Release drops the job's registration; the unit is released when no
	// other job holds it.
	Release(id string)
	// Recheck queues the ownership check of the jobs without blocking.
	Recheck(ids ...string)
}

// ownershipWaitMessage answers a restart whose rebuilt job waits for
// ownership.
const ownershipWaitMessage = "high availability: another Agent collects this job; it stays in standby."

// ownershipWaitError is the activation error of a shared job whose member
// does not collect its unit. It carries the unit for the waiting commit.
type ownershipWaitError struct {
	unit ownershipunit.Unit
}

func (e *ownershipWaitError) Error() string {
	return "high availability: another Agent collects this job"
}

func newOwnershipWait(id string, unit ownershipunit.Unit) error {
	return &collectorapi.ActivationDependencyUnavailableError{
		Kind: OwnershipDependencyKind,
		Name: id,
		Cause: &ownershipWaitError{
			unit: unit,
		},
	}
}

// ownershipWaitUnit returns the unit of an ownership wait. A wait whose
// cleanup failed retains ownership and is not a wait.
func ownershipWaitUnit(err error) (ownershipunit.Unit, bool) {
	var wait *ownershipWaitError
	if lifecycle.OwnershipRetained(err) || !errors.As(err, &wait) {
		return ownershipunit.Unit{}, false
	}
	return wait.unit, true
}

// ownershipCollects is the advisory gate read of a constructed shared job.
// Without a gate every job collects.
func (f *Factory) ownershipCollects(id string, unit ownershipunit.Unit) bool {
	if f == nil || f.config.Ownership == nil {
		return true
	}
	return f.config.Ownership.Collects(id, unit)
}

// ownershipDecides is the deciding gate read of a constructed shared job.
// Without a gate every job collects.
func (f *Factory) ownershipDecides(id string, unit ownershipunit.Unit) bool {
	if f == nil || f.config.Ownership == nil {
		return true
	}
	return f.config.Ownership.Decide(id, unit)
}

func (dcjc *DynCfgJobController) ownershipGate() OwnershipGate {
	if dcjc == nil || dcjc.factory == nil {
		return nil
	}
	return dcjc.factory.config.Ownership
}

// publishedStatus is the status a transition publishes. A job whose
// committed activation waits for ownership stays accepted internally and is
// published as standby while that activation stays parked: any new activation
// clears the wait. The one a dependency change retains for a waiting job
// (prepareDependentStop) keeps it, so that stop publishes restatedStatus.
func (dcjc *DynCfgJobController) publishedStatus(id string, status dyncfg.Status) dyncfg.Status {
	return dcjc.ownershipStatus(id, status, false)
}

// restatedStatus is the status published by a frame that restates an unchanged
// record, or one that keeps its ownership wait. The record still waits for
// ownership whatever its activation does meanwhile: a command's preflight
// suspends the parked activation, and a dependency change retains a new one
// for it (prepareDependentStop); the resumed activation decides again before
// it commits. Neither commits an outcome, so a restatement shows standby until
// a commit moves the record.
func (dcjc *DynCfgJobController) restatedStatus(id string, status dyncfg.Status) dyncfg.Status {
	return dcjc.ownershipStatus(id, status, true)
}

func (dcjc *DynCfgJobController) ownershipStatus(id string, status dyncfg.Status, restated bool) dyncfg.Status {
	if status != dyncfg.StatusAccepted || dcjc.ownershipGate() == nil || dcjc.scheduler == nil {
		return status
	}
	if !dcjc.candidates.ownershipWait(id) {
		return status
	}
	if restated || dcjc.scheduler.accepted.parked(id) {
		return dyncfg.StatusStandby
	}
	return status
}

// prepareOwnershipAdmission commits the wait an ownership admission chose:
// the standby wait, or the node rule's refusal.
func (dcjc *DynCfgJobController) prepareOwnershipAdmission(
	ctx context.Context,
	attempt acceptedActivationAttempt,
	current lifecycle.ReadyResource,
	scope lifecycle.ResourceTransactionScope,
	permit lifecycle.LongLivedPermit,
	admission ownershipAdmission,
) (lifecycle.PreparedResourceTransaction, error) {
	switch admission.verdict {
	case ownershipStandby:
		return dcjc.prepareOwnershipWait(ctx, attempt, current, scope, permit, admission.resolution)
	case ownershipRefused:
		return dcjc.prepareNodeConflictWait(ctx, attempt, current, scope, permit, admission)
	default:
		return nil, errors.New("job output: ownership admission commits no wait")
	}
}

// prepareOwnershipWait commits a shared job that does not collect: accepted
// in the graph, published as standby, with its activation parked on the
// ownership dependency. No job configuration failure is recorded, and a
// restart waiting for this activation is answered.
func (dcjc *DynCfgJobController) prepareOwnershipWait(
	ctx context.Context,
	attempt acceptedActivationAttempt,
	current lifecycle.ReadyResource,
	scope lifecycle.ResourceTransactionScope,
	permit lifecycle.LongLivedPermit,
	resolution ownershipResolution,
) (lifecycle.PreparedResourceTransaction, error) {
	unit := resolution.unit
	token := attempt.spec.work.Token
	delta, err := dcjc.candidates.prepareOutcome(
		scope.ID,
		token,
		candidateOutcome{
			Kind:          candidateWaiting,
			Listed:        true,
			AdmitWaiting:  true,
			OwnershipWait: true,
			Ownership:     resolution,
		},
		dcjc.scheduler.retries.now(),
	)
	if err != nil {
		return nil, err
	}
	postimage, err := candidateGraphBinding(scope.ID, delta.Decision.Binding)
	if err != nil {
		return nil, err
	}
	prepared, err := dcjc.prepareCandidateDecision(ctx, scope, current, permit, delta, candidateDecisionOptions{
		lifecycle: preparedJobConfigLifecycle{
			identity: dcjc.postimageJobConfigLifecycleGraphState(postimage).identity,
		},
		restart: restartObservationTransition{
			settlement: &activationRestartSettlement{
				work: token,
				result: rejectedResult(jobFailure{
					class:   failureUnavailable,
					message: ownershipWaitMessage,
				}),
			},
		},
		published: dyncfg.StatusStandby,
	})
	if err != nil {
		return nil, err
	}
	gate := dcjc.ownershipGate()
	// The commit registered unit and held the node; the wait only reads the
	// decision.
	wait := func() {
		if !dcjc.scheduler.accepted.waitForOwnership(scope.ID, attempt.token) || gate == nil {
			return
		}
		// A unit another job of this member holds, a unit past the no-answer
		// grace or an invalid unit collects at once; no change follows.
		if gate.Wait(scope.ID, unit) {
			dcjc.NotifyDependencyChanged(OwnershipDependencyKind, scope.ID)
		}
	}
	return &candidateCompletionTransaction{
		PreparedResourceTransaction: prepared,
		applied:                     composeAfterApply(wait, attempt.markApplied()),
	}, nil
}

// ownershipInstalled records an installed shared successor with the gate.
// The installing commit already reconciled the job's claim: it registered
// the unit and held the node, and an unshared successor released the unit of
// its shared predecessor.
func (dcjc *DynCfgJobController) ownershipInstalled(id string, successor PreparedJob) func() {
	gate := dcjc.ownershipGate()
	if gate == nil || successor.state == nil {
		return nil
	}
	if _, shared := successor.state.constructed.OwnershipUnit(); !shared {
		return nil
	}
	return func() { gate.Installed(id) }
}

func (dcjc *DynCfgJobController) ownershipStopped(id string) func() {
	gate := dcjc.ownershipGate()
	if gate == nil {
		return nil
	}
	return func() { gate.Stopped(id) }
}

var ownershipCheckSequence atomic.Uint64

// CheckOwnership submits the ownership check of a job on its lane. It returns
// once the check is admitted; a run that is stopping rejects it.
func (dcjc *DynCfgJobController) CheckOwnership(ctx context.Context, id string) error {
	if dcjc == nil || dcjc.commands == nil || id == "" {
		return errors.New("job output: ownership check is unavailable")
	}
	return dcjc.commands.SubmitPrepared(ctx, jobmgr.Request{
		UID:     fmt.Sprintf("jobmgr-ownership-check-%d-%d", dcjc.generation, ownershipCheckSequence.Add(1)),
		LaneKey: id,
		Source:  lifecycle.SourceJobManager,
		Route:   "internal/jobs/ownership-check",
	}, dcjc.planOwnershipCheck(id))
}

// planOwnershipCheck stops an installed shared job whose member no longer
// collects its unit, or an installed job whose vnode changed how it is
// shared since the job was built, keeps it enabled, and re-arms accepted
// activation in the same transaction. The re-armed activation reaches the
// gate and commits the standby wait or installs again.
//
// A job that is not installed and whose claim was resolved from a vnode
// reshared since is re-armed on its record (prepareOwnershipRearm). Every
// other job is left alone.
func (dcjc *DynCfgJobController) planOwnershipCheck(id string) jobmgr.WorkPlan {
	return jobmgr.WorkPlan{
		Claims:     []string{DynCfgJobGraphClaim},
		NoResponse: true,
		Transaction: &jobmgr.ResourceTransactionPlan{
			ID: id,
			Prepare: func(ctx context.Context, current lifecycle.ReadyResource, scope lifecycle.ResourceTransactionScope, permit lifecycle.LongLivedPermit) (lifecycle.PreparedResourceTransaction, error) {
				if permit.Valid() || scope.ID != id {
					return nil, errors.New("job output: invalid ownership check scope")
				}
				record, exists := dcjc.graph.Lookup(id)
				if err := validateGraphResourcePair(record, exists, current, scope); err != nil {
					return nil, err
				}
				gate := dcjc.ownershipGate()
				if gate == nil || !exists {
					return dcjc.noop(scope, current, permit, noResponseResult())
				}
				if current == nil {
					if !dcjc.claimResharedSinceBuild(id) {
						return dcjc.noop(scope, current, permit, noResponseResult())
					}
					return dcjc.prepareOwnershipRearm(ctx, scope, permit, id)
				}
				if dcjc.claimResharedSinceBuild(id) {
					return dcjc.prepareDependentStop(ctx, record, current, scope, permit, false, nil)
				}
				if collect, registered := gate.Granted(id); collect || !registered {
					return dcjc.noop(scope, current, permit, noResponseResult())
				}
				return dcjc.prepareDependentStop(ctx, record, current, scope, permit, false, nil)
			},
		},
	}
}

// prepareOwnershipRearm re-arms a job that is not installed and whose claim
// was resolved from a vnode reshared since (claimResharedSinceBuild). The record decides how
// (prepareRearm): a job in automatic retry backoff builds at once, a blocked
// or dormant job commits its record as it is, which turns the stale claim
// dormant, and a build in flight or a waiting activation is left to the
// build it runs or the vnode notification wakes. Every path is the record's
// ordinary transition, so quarantine, the containment fuse, framework blocks
// and the provider's minimum retry delay still decide when the job builds.
func (dcjc *DynCfgJobController) prepareOwnershipRearm(ctx context.Context, scope lifecycle.ResourceTransactionScope, permit lifecycle.LongLivedPermit, id string) (lifecycle.PreparedResourceTransaction, error) {
	delta, err := dcjc.candidates.prepareRearm(id, dcjc.scheduler.retries.now())
	if err != nil {
		return nil, err
	}
	return dcjc.prepareCandidateDecision(ctx, scope, nil, permit, delta)
}
