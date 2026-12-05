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
}

func sharedResolution(config confgroup.Config, unit ownershipunit.Unit) ownershipResolution {
	return ownershipResolution{
		known:  true,
		shared: true,
		unit:   unit,
		config: config,
	}
}

// builtResolution is the resolution of a constructed job.
func builtResolution(config confgroup.Config, job interface {
	OwnershipUnit() (ownershipunit.Unit, bool)
}) ownershipResolution {
	unit, shared := job.OwnershipUnit()
	return ownershipResolution{
		known:  true,
		shared: shared,
		unit:   unit,
		config: config,
	}
}

// OwnershipClaim is a job's committed claim on its ownership unit. The gate
// holds a registration exactly while a claim exists: held, or dormant until
// the gate's deadline for it.
type OwnershipClaim struct {
	Unit ownershipunit.Unit
	// Claimant is the UID of the configuration whose build resolved the unit.
	Claimant string
	// Dormant marks a claim no known claimant collects; it ends at its
	// deadline.
	Dormant bool
}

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

// nextClaim derives a record's claim on its unit from the claim before the
// change, the record after it and what the change's build resolved.
// prepareOwnershipClaim stores the result in candidateRecord.claim; nothing
// else writes it.
//
// A claimant that needs no operator action to collect keeps its unit: a
// failed job does not fail over. A claim no known claimant collects is
// dormant.
func nextClaim(prior *OwnershipClaim, d *candidateDelta) *OwnershipClaim {
	res := d.resolution
	if prior == nil && (!res.known || !res.shared) {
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
		if !res.shared {
			return nil
		}
		return &OwnershipClaim{
			Unit:     res.unit,
			Claimant: uid,
		}
	}
	if prior == nil {
		return nil
	}
	switch {
	case r.Enablement == candidatePassive:
		return dormantClaim(prior)
	case uid == prior.Claimant:
		return heldClaim(prior)
	case r.Active != nil && (r.Phase == candidatePreparing || r.Phase == candidateStarting):
		// A changed claimant's build is in flight; it resolves the unit. Until
		// then the claim stays as it was: held, or dormant with its deadline,
		// so a build that never resolves cannot restart the bound.
		return prior
	default:
		return dormantClaim(prior)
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

func dormantClaim(prior *OwnershipClaim) *OwnershipClaim {
	if prior.Dormant {
		return prior
	}
	claim := *prior
	claim.Dormant = true
	return &claim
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

// prepareOwnershipClaim derives the claim of a delta about to commit and
// returns the gate reconcile for its apply, nil when the job has no claim
// before or after. The prior claim is the gate's registration: a dormant
// claim the gate released at its deadline is no claim, and the commit clears
// it from the record.
func (dcjc *DynCfgJobController) prepareOwnershipClaim(delta *candidateDelta) func() {
	gate := dcjc.ownershipGate()
	if gate == nil || delta.Decision.Ignored {
		return nil
	}
	var prior *OwnershipClaim
	if delta.before == nil || delta.before.claim != nil {
		// A job's first record in a run finds the claim carried across the
		// reload, if any.
		if unit, claimant, dormant, ok := gate.Claim(delta.name); ok {
			prior = &OwnershipClaim{
				Unit:     unit,
				Claimant: claimant,
				Dormant:  dormant,
			}
		}
	}
	next := nextClaim(prior, delta)
	delta.after.claim = next // a claim the gate released ends here too
	if prior == nil && next == nil {
		return nil // nothing registered before or after
	}
	id := delta.name
	if next == nil {
		return func() { gate.Release(id) }
	}
	return func() { gate.Reconcile(id, next.Unit, next.Claimant, next.Dormant) }
}
