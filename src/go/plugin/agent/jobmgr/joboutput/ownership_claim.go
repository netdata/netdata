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
// record after it and what the change's build resolved.
// prepareOwnershipClaim stores the result in candidateRecord.claim; nothing
// else writes it.
//
// A claimant that needs no operator action to collect keeps its unit: a
// failed job does not fail over. A claim no known claimant collects is
// dormant, holds no node, and a node-only claim ends there instead.
func nextClaim(prior *OwnershipClaim, d *candidateDelta) *OwnershipClaim {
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
		return resolvedClaim(prior, res, uid)
	}
	if prior == nil {
		return nil
	}
	switch {
	case r.Enablement == candidatePassive:
		return dormantClaim(prior)
	case uid == prior.Claimant:
		return withoutRefusedNode(heldClaim(prior), res)
	case r.Active != nil && (r.Phase == candidatePreparing || r.Phase == candidateStarting):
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
// otherwise holds none.
func resolvedClaim(prior *OwnershipClaim, res ownershipResolution, uid string) *OwnershipClaim {
	var node *nodeHolding
	switch {
	case res.ruled:
		node = res.node
	case prior.HoldsNode() && !prior.Dormant && res.node != nil && prior.node.sameSource(*res.node):
		node = prior.node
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

// prepareOwnershipClaim derives the claim of a delta about to commit and
// returns the hook for its apply, nil when the job has no claim before or
// after. The hook makes the gate's registration equal the unit claim and the
// node index equal the held claim's node.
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
	if delta.before != nil {
		recorded = delta.before.claim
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
	next := nextClaim(prior, delta)
	delta.after.claim = next // a claim the gate released ends here too

	var priorNode, nextNode *nodeHolding
	if recorded != nil {
		priorNode = recorded.node
	}
	if next != nil {
		nextNode = next.node
	}
	priorUnit, nextUnit := prior.HoldsUnit(), next.HoldsUnit()
	refused := delta.resolution.nodeRefused
	if !priorUnit && !nextUnit && priorNode == nil && nextNode == nil && !refused {
		return nil // nothing registered or held before or after
	}
	id := delta.name
	return func() {
		switch {
		case nextUnit:
			gate.Reconcile(id, next.Unit, next.Claimant, next.Dormant)
		case priorUnit:
			gate.Release(id)
		}
		switch {
		case refused:
			dcjc.wakeNodeConflicts(dcjc.nodes.refuse(id))
		case priorNode != nextNode:
			dcjc.holdNode(id, nextNode)
		}
	}
}
