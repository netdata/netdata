// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// ownershipResolution is what a build learned about the sharing of the
// configuration it built. Only a build knows it: sharing comes from the
// configuration, the module default and the vnode together.
type ownershipResolution struct {
	known  bool
	shared bool
	unit   ownershipunit.Unit
	config confgroup.Config // the configuration that was built
	// node is the node the built job writes, named by its source; nil when
	// it writes none known from configuration.
	node *nodeHolding
	// ruled marks a build that passed the node rule. Only such a build sets
	// the claim's node.
	ruled bool
	// nodeRefused marks a node-conflict wait: the claim holds no node. A
	// refusal resolves nothing, so the unit follows the other rules: an
	// unchanged claimant keeps it held, a changed one leaves it dormant.
	nodeRefused bool
	// epoch is the node index epoch the decision read; the commit verifies it.
	epoch ownershipEpoch
	// rebuilding marks the wait of a busy, stale or superseded activation,
	// which builds again when the wait ends: that build resolves the claim,
	// so the wait's commit keeps a stale one. A later commit does not see it.
	rebuilding bool
}

// sharedResolution is the resolution of a shared job that waits for
// ownership after passing the node rule.
func sharedResolution(config confgroup.Config, unit ownershipunit.Unit, node *nodeHolding) ownershipResolution {
	return ownershipResolution{
		known:  true,
		shared: true,
		unit:   unit,
		config: config,
		node:   node,
		ruled:  true,
	}
}

// builtResolution is the resolution of a constructed job that passed the
// node rule and installs.
func builtResolution(config confgroup.Config, job ConstructedJob) ownershipResolution {
	unit, shared := job.OwnershipUnit()
	return ownershipResolution{
		known:  true,
		shared: shared,
		unit:   unit,
		config: config,
		node:   job.nodeHolding,
		ruled:  true,
	}
}

// nodeRefusedResolution is the resolution of a job the node rule refused.
func nodeRefusedResolution() ownershipResolution {
	return ownershipResolution{
		nodeRefused: true,
	}
}

// OwnershipClaim is a job's committed claim on its ownership unit and on the
// node it writes. The gate holds a registration while a unit claim is held,
// and while it is dormant until the gate's deadline for it. The node index
// holds the claim's node while the claim is held.
type OwnershipClaim struct {
	Unit ownershipunit.Unit
	// Claimant is the UID of the configuration whose build resolved the unit.
	Claimant string
	// Dormant marks a claim no known claimant collects; it ends at its
	// deadline.
	Dormant bool
	// node is the node the claim holds for the node rule, named by its
	// source (the vnode the job reports into, or the node a shared job's
	// collector declares), so a live vnode edit needs no change here. nil
	// while dormant, and until a build passes the node rule.
	node *nodeHolding
	// nodeOnly marks the claim of an unshared job that reports into a vnode:
	// it holds a node and no unit, and never reaches the gate.
	nodeOnly bool
}

// HoldsNode reports whether the claim holds a node for the node rule.
func (c *OwnershipClaim) HoldsNode() bool { return c != nil && c.node != nil }

// HoldsUnit reports whether the claim is on an ownership unit.
func (c *OwnershipClaim) HoldsUnit() bool { return c != nil && !c.nodeOnly }

// claimant is the configuration a record pursues: its executing work, or its
// binding when nothing executes. A tentative Proposal is not a claimant until
// it is promoted.
func claimant(r *candidateRecord) (confgroup.Config, bool) {
	switch {
	case r.Active != nil:
		return r.Active.Config, true
	case r.Binding != nil:
		return r.Binding.Config, true
	default:
		return nil, false
	}
}

// nextClaim derives a record's claim from the claim before the change, the
// record after it and what the change's build resolved. stale reports that
// the vnode the prior claim was resolved from has been reshared since.
// prepareOwnershipClaim stores the result in candidateRecord.claim; nothing
// else writes it.
//
// A claimant that needs no operator action to collect keeps its unit: a
// failed job does not fail over. A claim no known claimant collects is
// dormant, holds no node, and a node-only claim ends there instead. A commit
// that resolves nothing and leaves no build to resolve it keeps a held claim
// only while its vnode is shared as it was built: a stale claim is dormant
// until a build resolves the new one. A build is in flight while the record
// prepares or starts it, or waits with work its wait did not park
// (buildInFlight): a resumed wait, or one a dependency change rebuilds.
func nextClaim(prior *OwnershipClaim, d *candidateDelta, stale bool) *OwnershipClaim {
	res := d.resolution
	if prior == nil && (!res.known || !res.shared && res.node == nil) {
		return nil // the common unshared case: no claim before or after
	}
	r := d.after
	if r.Enablement == candidateDisabled || r.Phase == candidateFailedManual ||
		r.Phase == candidateBlocked && r.Block == candidateBlockQuarantined {
		return nil
	}
	config, ok := claimant(r)
	if !ok {
		// A removed public job with nothing left to pursue ends the claim.
		// Otherwise nothing pursues a configuration yet, as with no record.
		if prior == nil || d.Decision.Remove {
			return nil
		}
		return dormantClaim(prior)
	}
	uid := config.UID()
	if res.known && res.config.UID() == uid {
		return resolvedClaim(prior, res, uid, stale)
	}
	if prior == nil {
		return nil
	}
	inFlight := r.buildInFlight()
	switch {
	case r.Enablement == candidatePassive:
		return dormantClaim(prior)
	case uid == prior.Claimant:
		// A stale claim waits for a build to resolve the new one: a build in
		// flight, one the commit starts, or one that follows its wait.
		if stale && !inFlight && d.Decision.Work == nil && !res.rebuilding {
			return dormantClaim(prior)
		}
		return withoutRefusedNode(heldClaim(prior), res)
	case inFlight:
		// A changed claimant's build is in flight; it resolves the unit. Until
		// then the claim stays as it was: held, or dormant with its deadline,
		// so a build that never resolves cannot restart the bound.
		return withoutRefusedNode(prior, res)
	default:
		return dormantClaim(prior)
	}
}

// resolvedClaim is the claim of a claimant whose build resolved its sharing.
// A build that passed the node rule sets the node. A failed build never
// does: it keeps the node it held when it resolved the same node, and
// otherwise holds none. A kept node whose vnode was reshared since its build
// takes the failed build's, so the index holds the sharing the job was last
// built with.
func resolvedClaim(prior *OwnershipClaim, res ownershipResolution, uid string, stale bool) *OwnershipClaim {
	var node *nodeHolding
	switch {
	case res.ruled:
		node = res.node
	case prior.HoldsNode() && !prior.Dormant && res.node != nil && prior.node.sameSource(*res.node):
		node = prior.node
		if stale {
			node = res.node
		}
	}
	if !res.shared {
		if node == nil {
			return nil
		}
		return &OwnershipClaim{
			Claimant: uid,
			node:     node,
			nodeOnly: true,
		}
	}
	return &OwnershipClaim{
		Unit:     res.unit,
		Claimant: uid,
		node:     node,
	}
}

func heldClaim(prior *OwnershipClaim) *OwnershipClaim {
	if !prior.Dormant {
		return prior
	}
	claim := *prior
	claim.Dormant = false
	return &claim
}

// dormantClaim is prior turned dormant: it holds no node, and a node-only
// claim ends.
func dormantClaim(prior *OwnershipClaim) *OwnershipClaim {
	if prior.nodeOnly {
		return nil
	}
	if prior.Dormant {
		return prior
	}
	claim := *prior
	claim.Dormant = true
	claim.node = nil
	return &claim
}

// withoutRefusedNode drops the node of a claim whose job the node rule
// refused; the claim keeps its unit while the job waits.
func withoutRefusedNode(claim *OwnershipClaim, res ownershipResolution) *OwnershipClaim {
	if !res.nodeRefused || !claim.HoldsNode() {
		return claim
	}
	if claim.nodeOnly {
		return nil
	}
	next := *claim
	next.node = nil
	return &next
}

// OwnershipClaim returns the committed claim of the job's record and whether
// the record is enabled. Tests compare it with the gate's registrations.
func (dcjc *DynCfgJobController) OwnershipClaim(id string) (claim *OwnershipClaim, enabled bool) {
	if dcjc == nil || dcjc.candidates == nil {
		return nil, false
	}
	c := dcjc.candidates
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.records[id]
	if r == nil {
		return nil, false
	}
	return r.claim, r.Enablement == candidateEnabled
}

// NodeHeld reports whether the node index holds a node for the job. Tests
// compare it with the job's claim.
func (dcjc *DynCfgJobController) NodeHeld(id string) bool {
	if dcjc == nil || dcjc.nodes == nil {
		return false
	}
	_, ok := dcjc.nodes.holding(id)
	return ok
}

// NodeIndexMismatch describes how the node index's old vnode ownerships
// disagree with its holdings and vnodes, or returns "" when they agree. Without
// a gate the vnode route does not keep the index current, and nothing reads it.
func (dcjc *DynCfgJobController) NodeIndexMismatch() string {
	if dcjc == nil || dcjc.nodes == nil || dcjc.ownershipGate() == nil {
		return ""
	}
	return dcjc.nodes.mismatch()
}

// NodeWaiting reports whether the node index holds the job as waiting on a
// node conflict, and whether its record's committed claim is a node refusal.
// Tests compare the two.
func (dcjc *DynCfgJobController) NodeWaiting(id string) (waiting, refused bool) {
	if dcjc == nil || dcjc.nodes == nil || dcjc.candidates == nil {
		return false, false
	}
	c := dcjc.candidates
	c.mu.Lock()
	if r := c.records[id]; r != nil {
		refused = r.nodeRefused
	}
	c.mu.Unlock()
	return dcjc.nodes.isWaiting(id), refused
}

// prepareOwnershipClaim derives the claim of a delta about to commit and
// returns the hook for its apply, nil when the job has no claim and no node
// refusal before or after. The hook makes the gate's registration equal the
// unit claim, the node index equal the held claim's node, and the index's
// waiting set hold the job exactly while its claim is a node refusal.
//
// The prior unit claim is the gate's registration: a dormant claim the gate
// released at its deadline is no claim, and the commit clears it from the
// record. The prior node is the record's: the index holds it.
func (dcjc *DynCfgJobController) prepareOwnershipClaim(delta *candidateDelta) func() {
	gate := dcjc.ownershipGate()
	if gate == nil || delta.Decision.Ignored {
		return nil
	}
	var recorded *OwnershipClaim
	wasRefused := false
	if delta.before != nil {
		recorded = delta.before.claim
		wasRefused = delta.before.nodeRefused
	}
	var prior *OwnershipClaim
	switch {
	case recorded.HoldsNode() && recorded.nodeOnly:
		prior = recorded
	case delta.before == nil || recorded != nil:
		// A job's first record in a run finds the claim carried across the
		// reload, if any; a carried claim holds no node.
		if unit, claimant, dormant, ok := gate.Claim(delta.name); ok {
			prior = &OwnershipClaim{
				Unit:     unit,
				Claimant: claimant,
				Dormant:  dormant,
			}
			if recorded != nil && !dormant {
				prior.node = recorded.node
			}
		}
	}
	// A successor from another module must resolve its own unit and node.
	var next *OwnershipClaim
	if delta.before == nil || delta.before.Identity == delta.after.Identity {
		next = nextClaim(prior, delta, dcjc.staleClaim(delta, prior))
	}
	delta.after.claim = next // a claim the gate released ends here too
	refused := delta.resolution.nodeRefused || wasRefused && parkedOnConflict(delta)
	delta.after.nodeRefused = refused

	var priorNode, nextNode *nodeHolding
	if recorded != nil {
		priorNode = recorded.node
	}
	if next != nil {
		nextNode = next.node
	}
	priorUnit, nextUnit := prior.HoldsUnit(), next.HoldsUnit()
	if !priorUnit && !nextUnit && priorNode == nil && nextNode == nil && !refused && !wasRefused {
		return nil // nothing registered, held or refused before or after
	}
	id := delta.name
	return func() {
		switch {
		case nextUnit:
			gate.Reconcile(id, next.Unit, next.Claimant, next.Dormant)
		case priorUnit:
			gate.Release(id)
		}
		if wasRefused && !refused {
			dcjc.nodes.unwait(id)
		}
		switch {
		case refused:
			dcjc.wakeNodeConflicts(dcjc.nodes.refuse(id))
		case priorNode != nextNode:
			dcjc.holdNode(id, nextNode)
		}
	}
}

// parkedOnConflict reports whether a delta leaves a refused job's activation
// parked on its node conflict: it does not commit that activation's outcome,
// and the same activation still waits. Such a commit, a new source of the job
// for example, keeps the refusal, so the job is woken when the conflict ends.
func parkedOnConflict(delta *candidateDelta) bool {
	before, after := delta.before, delta.after
	return !delta.outcome && after.Phase == candidateWaitingPhase && !after.OwnershipWait &&
		before.Active != nil && after.Active != nil && after.Active.Token == before.Active.Token
}

// staleClaim reports whether the prior claim was resolved from a vnode that
// has been reshared since (claimBuiltFrom). nextClaim consults it for an
// unchanged claimant only, so it does not compare claimants. It is the claim
// derivation's ownership read: a delta whose admission did not already read
// the node index records the epoch here, and the commit verifies it.
func (dcjc *DynCfgJobController) staleClaim(delta *candidateDelta, prior *OwnershipClaim) bool {
	built, ok := claimBuiltFrom(prior, delta.after)
	if !ok {
		return false
	}
	if !delta.resolution.epoch.read {
		delta.resolution.epoch = dcjc.readOwnershipEpoch()
	}
	return dcjc.resharedSinceBuild(&built)
}

// claimBuiltFrom returns what a record's claim was resolved from when that
// is a vnode: the node it holds, or, while it holds a unit and no node (a
// failed build sets none, and a claim held again has none until a build
// passes the node rule), the claimant's vnode pinned to the unit. A vnode
// job's unit is always the vnode's (ownershipunit.Job.Check).
func claimBuiltFrom(claim *OwnershipClaim, r *candidateRecord) (nodeHolding, bool) {
	switch {
	case claim == nil:
		return nodeHolding{}, false
	case claim.node != nil:
		return *claim.node, claim.node.vnode != ""
	case !claim.HoldsUnit():
		return nodeHolding{}, false
	}
	config, ok := claimant(r)
	if !ok || config.Vnode() == "" {
		return nodeHolding{}, false
	}
	return nodeHolding{
		vnode: config.Vnode(),
		pin:   unitOwnership(claim.Unit),
	}, true
}

// unitOwnership is the vnode ownership a shared vnode job's unit was resolved
// from.
func unitOwnership(unit ownershipunit.Unit) vnodeOwnership {
	return vnodeOwnership{
		nodeSharing: nodeSharing{
			shared: true,
			unit:   unit.ID,
			group:  unit.Group,
		},
		node: unit.Node,
	}
}

// readOwnershipEpoch returns the epoch an ownership read sees. Without a gate
// nothing is shared and nothing is read.
func (dcjc *DynCfgJobController) readOwnershipEpoch() ownershipEpoch {
	if dcjc.ownershipGate() == nil {
		return ownershipEpoch{}
	}
	return ownershipEpoch{
		value: dcjc.nodes.epoch.Load(),
		read:  true,
	}
}

// verifyOwnership is the commit's check that the ownership the delta applies
// still rests on what it read: by its admission (admitOwnership) or, failing
// that, by its claim derivation (staleClaim). It runs after the
// transaction's last yield of the job graph claim, so nothing can change the
// index between it and the apply.
func (dcjc *DynCfgJobController) verifyOwnership(delta *candidateDelta) error {
	if delta == nil || !delta.resolution.epoch.read {
		return nil
	}
	if dcjc.nodes.epoch.Load() == delta.resolution.epoch.value {
		return nil
	}
	return &candidatePreflightError{cause: errStaleOwnership}
}
