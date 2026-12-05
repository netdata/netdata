// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"context"
	"slices"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
)

// vnodeOwnershipNow returns a configured vnode's current ownership: from the
// node index when its jobs are indexed, otherwise from the vnode authority.
func (dcjc *DynCfgJobController) vnodeOwnershipNow(name string) (vnodeOwnership, bool) {
	if now, ok := dcjc.nodes.vnode(name); ok {
		return now, true
	}
	if dcjc.factory == nil || dcjc.factory.config.VnodeOwnership == nil {
		return vnodeOwnership{}, false
	}
	guid, ha, ok := dcjc.factory.config.VnodeOwnership(name)
	if !ok {
		return vnodeOwnership{}, false
	}
	return vnodeOwnershipFrom(name, guid, ha), true
}

// checkNodeRule returns the public error of a job whose holding breaks the
// node rule. Without an ownership gate no job is shared and nothing is
// checked.
func (dcjc *DynCfgJobController) checkNodeRule(id string, h *nodeHolding) error {
	if h == nil || dcjc.ownershipGate() == nil {
		return nil
	}
	node, sharing := h.node, h.sharing
	if h.vnode != "" {
		now, ok := dcjc.vnodeOwnershipNow(h.vnode)
		if !ok {
			return nil
		}
		node, sharing = now.node, now.nodeSharing
	}
	if other := dcjc.nodes.conflict(id, node, sharing, h.vnode); other != "" {
		return nodeConflictError(other)
	}
	return nil
}

// holdNode records the job's node holding, nil to drop it, in the apply of
// the commit that changes the node of its claim, and wakes jobs whose
// conflict the change may resolve.
func (dcjc *DynCfgJobController) holdNode(id string, h *nodeHolding) {
	var now vnodeOwnership
	if h != nil && h.vnode != "" {
		now, _ = dcjc.vnodeOwnershipNow(h.vnode)
	}
	dcjc.wakeNodeConflicts(dcjc.nodes.set(id, h, now))
}

func (dcjc *DynCfgJobController) wakeNodeConflicts(ids []string) {
	for _, id := range ids {
		dcjc.NotifyDependencyChanged(OwnershipDependencyKind, id)
	}
}

// prepareNodeConflictWait commits a job that breaks the node rule as
// accepted, its activation waiting on its ownership dependency. The commit
// records the job as waiting (prepareOwnershipClaim); a change of any node
// holding, or of a vnode, wakes it to check again. A restart waiting for this
// activation is answered with the conflict, as its preflight would.
func (dcjc *DynCfgJobController) prepareNodeConflictWait(
	ctx context.Context,
	attempt acceptedActivationAttempt,
	current lifecycle.ReadyResource,
	scope lifecycle.ResourceTransactionScope,
	permit lifecycle.LongLivedPermit,
	admission ownershipAdmission,
) (lifecycle.PreparedResourceTransaction, error) {
	conflict := admission.conflict
	jobmgr.ObserveDiagnostic(dcjc.diagnostics, jobmgr.DiagnosticEvent{
		Level:      jobmgr.DiagnosticWarning,
		Name:       "job not admitted by the high availability node rule",
		Resource:   scope.ID,
		State:      "waiting",
		Generation: dcjc.generation,
		Err:        conflict,
	})
	cause := &collectorapi.ActivationDependencyUnavailableError{
		Kind:  OwnershipDependencyKind,
		Name:  scope.ID,
		Cause: withJobConfigFailure(conflict, "ownership", "node_conflict"),
	}
	// The commit drops the node the job held and keeps its unit: the job no
	// longer writes the node it held, and it waits with its unit held.
	return dcjc.prepareDependencyWait(ctx, attempt, current, scope, permit, dependencyWait{
		cause:      cause,
		resolution: admission.resolution,
		restart: restartObservationTransition{
			settlement: &activationRestartSettlement{
				work: attempt.spec.work.Token,
				result: rejectedResult(jobFailure{
					class:   failureBadRequest,
					message: conflict.Error(),
				}),
			},
		},
	})
}

// preflightNodeRule checks the node rule for an interactive command's
// preflight: a job that would wait for ownership, or a built candidate.
func (dcjc *DynCfgJobController) preflightNodeRule(
	id string,
	cmd candidateCommand,
	stage *preparedJobCandidate,
	activation activationFailure,
) error {
	if unit, ok := ownershipWaitUnit(activation.err); ok {
		return dcjc.checkNodeRule(id, waitingHolding(cmd.config, unit))
	}
	if activation.err != nil || stage == nil {
		return nil
	}
	result, err := stage.inspect()
	if err != nil {
		return nil
	}
	return dcjc.checkNodeRule(id, result.candidate.nodeHolding)
}

// VnodeEditConflict returns the public error of a vnode edit that would make
// the jobs reporting into the vnode break the node rule.
func (dcjc *DynCfgJobController) VnodeEditConflict(next *vnodes.Config) error {
	if dcjc == nil || next == nil || dcjc.ownershipGate() == nil {
		return nil
	}
	if _, tracked := dcjc.nodes.vnode(next.Name); !tracked {
		return nil
	}
	now := vnodeConfigOwnership(next)
	if other := dcjc.nodes.conflict("", now.node, now.nodeSharing, next.Name); other != "" {
		return nodeConflictError(other)
	}
	return nil
}

// VnodeCommitted records a vnode's new ownership in the node index when the
// commit changed it; after is nil when the vnode was removed, before when it
// was added. The vnode route calls it in the apply of every transaction that
// commits the vnode, so no job check runs between the commit and the index
// update.
func (dcjc *DynCfgJobController) VnodeCommitted(name string, before, after *vnodes.Config) {
	if dcjc == nil || dcjc.ownershipGate() == nil {
		return
	}
	var was, now vnodeOwnership // a missing vnode writes no node
	if before != nil {
		was = vnodeConfigOwnership(before)
	}
	if after != nil {
		now = vnodeConfigOwnership(after)
	}
	if was != now {
		dcjc.nodes.rekey(name, now)
	}
}

// VnodeChanged follows every committed vnode change, added, updated, removed
// or acquired: it queues the ownership check of each job whose committed
// claim was resolved from the vnode before it changed how its jobs are
// shared, and wakes the jobs waiting on a node conflict. The check rebuilds
// the job in any state but a build in flight (planOwnershipCheck). Jobs
// waiting on the vnode are woken by its dependency notification. It never
// blocks.
func (dcjc *DynCfgJobController) VnodeChanged(name string) {
	gate := dcjc.ownershipGate()
	if gate == nil {
		return
	}
	// Only claims whose vnode changed how they are shared are checked; the
	// jobs of a vnode without ha follow the edit through the live path.
	if stale := dcjc.vnodeClaimsReshared(name); len(stale) != 0 {
		gate.Recheck(stale...)
	}
	dcjc.wakeNodeConflicts(dcjc.nodes.waiters())
}

// vnodeClaimsReshared returns the jobs whose committed claim was resolved
// from the vnode and is stale: the vnode changed how its jobs are shared
// since. It reads every record: it runs once per vnode commit.
func (dcjc *DynCfgJobController) vnodeClaimsReshared(name string) []string {
	type claimed struct {
		id    string
		built nodeHolding
	}
	var claims []claimed
	c := dcjc.candidates
	c.mu.Lock()
	for id, r := range c.records {
		if built, ok := claimBuiltFrom(r.claim, r); ok && built.vnode == name {
			claims = append(claims, claimed{id: id, built: built})
		}
	}
	c.mu.Unlock()
	var ids []string
	for _, claim := range claims {
		if dcjc.resharedSinceBuild(&claim.built) {
			ids = append(ids, claim.id)
		}
	}
	slices.Sort(ids)
	return ids
}

// claimResharedSinceBuild reports whether the vnode the job's committed claim
// was resolved from changed how its jobs are shared since (claimBuiltFrom).
func (dcjc *DynCfgJobController) claimResharedSinceBuild(id string) bool {
	c := dcjc.candidates
	c.mu.Lock()
	r := c.records[id]
	var built nodeHolding
	ok := false
	if r != nil {
		built, ok = claimBuiltFrom(r.claim, r)
	}
	c.mu.Unlock()
	return ok && dcjc.resharedSinceBuild(&built)
}
