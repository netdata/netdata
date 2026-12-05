// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"context"
	"slices"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
)

// vnodeOwnershipNow reads a configured vnode's current ownership.
func (dcjc *DynCfgJobController) vnodeOwnershipNow(name string) (vnodeOwnership, bool) {
	if dcjc == nil || dcjc.factory == nil || dcjc.factory.config.Vnode == nil {
		return vnodeOwnership{}, false
	}
	snapshot, ok := dcjc.factory.config.Vnode(name)
	if !ok || snapshot.Vnode == nil {
		return vnodeOwnership{}, false
	}
	return vnodeOwnershipOf(snapshot), true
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
	if other := dcjc.nodes.conflict(id, node, sharing, h.vnode, dcjc.vnodeOwnershipNow); other != "" {
		return nodeConflictError(other)
	}
	return nil
}

// holdNode records the job's node holding in the apply of the commit that
// installs it or parks it in standby, and wakes jobs whose conflict the
// change may resolve.
func (dcjc *DynCfgJobController) holdNode(id string, h *nodeHolding) {
	dcjc.wakeNodeConflicts(dcjc.nodes.set(id, h))
}

func (dcjc *DynCfgJobController) wakeNodeConflicts(ids []string) {
	for _, id := range ids {
		dcjc.NotifyDependencyChanged(OwnershipDependencyKind, id)
	}
}

// prepareNodeJobChange drops the node holding of a job that a graph change
// removes, disables or leaves without ha and vnode.
func (dcjc *DynCfgJobController) prepareNodeJobChange(id string, postimage *dyncfg.GraphConfig) func() {
	if _, ok := dcjc.nodes.holding(id); !ok || keepsNodeHolding(postimage) {
		return nil
	}
	return func() { dcjc.holdNode(id, nil) }
}

// prepareNodeConflictWait commits a job that breaks the node rule as
// accepted, its activation waiting on its ownership dependency. A change of
// any node holding, or of a vnode, wakes it to check again.
func (dcjc *DynCfgJobController) prepareNodeConflictWait(
	ctx context.Context,
	attempt acceptedActivationAttempt,
	current lifecycle.ReadyResource,
	scope lifecycle.ResourceTransactionScope,
	permit lifecycle.LongLivedPermit,
	conflict error,
) (lifecycle.PreparedResourceTransaction, error) {
	jobmgr.ObserveDiagnostic(dcjc.diagnostics, jobmgr.DiagnosticEvent{
		Level:      jobmgr.DiagnosticWarning,
		Name:       "job not admitted by the high availability node rule",
		Resource:   scope.ID,
		State:      "waiting",
		Generation: dcjc.generation,
		Err:        conflict,
	})
	dcjc.nodes.wait(scope.ID)
	cause := &collectorapi.ActivationDependencyUnavailableError{
		Kind:  OwnershipDependencyKind,
		Name:  scope.ID,
		Cause: withJobConfigFailure(conflict, "ownership", "node_conflict"),
	}
	prepared, err := dcjc.prepareControllerWait(ctx, attempt, current, scope, permit, cause, nil)
	if err != nil {
		return nil, err
	}
	// A job refused on its new node no longer writes the node it held.
	return &candidateCompletionTransaction{
		PreparedResourceTransaction: prepared,
		applied:                     func() { dcjc.wakeNodeConflicts(dcjc.nodes.refuse(scope.ID)) },
	}, nil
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
	if len(dcjc.nodes.vnodeHolders(next.Name)) == 0 {
		return nil
	}
	vnode := next.VirtualNode
	now := vnodeOwnershipOf(jobruntime.VnodeSnapshot{
		Vnode: &vnode,
		HA:    next.HA,
	})
	if other := dcjc.nodes.conflict("", now.node, now.nodeSharing, next.Name, dcjc.vnodeOwnershipNow); other != "" {
		return nodeConflictError(other)
	}
	return nil
}

// VnodeChanged follows a committed vnode change: it queues the ownership
// check of the vnode's jobs whose sharing, unit or node changed, which
// rebuilds the installed ones, and wakes jobs waiting on a node conflict.
// Jobs waiting on the vnode are woken by its dependency notification. It
// never blocks.
func (dcjc *DynCfgJobController) VnodeChanged(name string) {
	gate := dcjc.ownershipGate()
	if gate == nil {
		return
	}
	// Only jobs whose vnode changed how they are shared are checked; the
	// jobs of a vnode without ha follow the edit through the live path.
	holders := slices.DeleteFunc(dcjc.nodes.vnodeHolders(name), func(id string) bool {
		return !dcjc.vnodeResharedSinceBuild(id)
	})
	if len(holders) != 0 {
		gate.Recheck(holders...)
	}
	dcjc.wakeNodeConflicts(dcjc.nodes.takeWaiting())
}

// vnodeResharedSinceBuild reports whether the vnode an installed job reports
// into changed how its jobs are shared since the job was built.
func (dcjc *DynCfgJobController) vnodeResharedSinceBuild(id string) bool {
	h, ok := dcjc.nodes.holding(id)
	if !ok || h.vnode == "" {
		return false
	}
	now, ok := dcjc.vnodeOwnershipNow(h.vnode)
	return ok && h.pin.rebuilds(now)
}
