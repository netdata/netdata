// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// Ownership admission: what a commit applies about a job's ownership (the
// vnode the job was built with, the node rule, the deciding read and the
// resolution) is decided by admitOwnership after the activation's last yield
// of the job graph claim, and the commit verifies that it still rests on the
// node index it read. A decision that no longer does is rebuilt, never
// committed.

// ownershipEpoch is the node index epoch an ownership read saw.
type ownershipEpoch struct {
	value uint64
	read  bool
}

// errStaleOwnership marks an ownership decision whose node index changed
// before its commit. The job builds again and decides against the index as
// it is now.
var errStaleOwnership = errors.New("job output: high availability ownership changed during preparation")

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
// still rests on what it read. It runs after the transaction's last yield of
// the job graph claim, so nothing can change the index between it and the
// apply.
func (dcjc *DynCfgJobController) verifyOwnership(delta *candidateDelta) error {
	if delta == nil || !delta.resolution.epoch.read {
		return nil
	}
	if dcjc.nodes.epoch.Load() == delta.resolution.epoch.value {
		return nil
	}
	return &candidatePreflightError{cause: errStaleOwnership}
}

// builtOutcome is a build's result as ownership admission reads it: a
// constructed job, a shared job whose member does not collect its unit
// (waitUnit), or a failure.
type builtOutcome struct {
	config   confgroup.Config
	job      *ConstructedJob
	waitUnit *ownershipunit.Unit
	failure  *autoDetectionFailure
}

// holding is the node the built job writes, as its build saw it.
func (o builtOutcome) holding() *nodeHolding {
	switch {
	case o.job != nil:
		return o.job.nodeHolding
	case o.waitUnit != nil:
		return waitingHolding(o.config, *o.waitUnit)
	case o.failure != nil:
		return o.failure.node
	default:
		return nil
	}
}

type ownershipVerdict uint8

const (
	// ownershipCommit installs the constructed job, or commits the failure.
	ownershipCommit ownershipVerdict = iota
	// ownershipStandby commits the standby wait of a shared job whose member
	// does not collect its unit.
	ownershipStandby
	// ownershipRefused commits the wait of a job the node rule refused.
	ownershipRefused
)

// ownershipAdmission is how a built job's outcome commits. Its resolution
// carries the epoch the decision read.
type ownershipAdmission struct {
	verdict    ownershipVerdict
	resolution ownershipResolution
	conflict   error // the node rule's public error of a refusal
}

// admitOwnership decides what the commit of a built job applies about its
// ownership. A job whose vnode was reshared since the build is stale and
// builds again. Otherwise the node rule and, for a constructed shared job, the
// deciding gate read choose between installing, standby and refusal; a
// failure commits what its build resolved.
func (dcjc *DynCfgJobController) admitOwnership(id string, built builtOutcome) (ownershipAdmission, error) {
	epoch := dcjc.readOwnershipEpoch()
	holding := built.holding()
	if dcjc.resharedSinceBuild(holding) {
		return ownershipAdmission{}, staleVnodeError()
	}
	admission := func(verdict ownershipVerdict, resolution ownershipResolution) ownershipAdmission {
		resolution.epoch = epoch
		return ownershipAdmission{
			verdict:    verdict,
			resolution: resolution,
		}
	}
	if built.failure != nil {
		return admission(ownershipCommit, built.failure.ownership(built.config)), nil
	}
	if conflict := dcjc.checkNodeRule(id, holding); conflict != nil {
		refused := admission(ownershipRefused, nodeRefusedResolution())
		refused.conflict = conflict
		return refused, nil
	}
	if built.waitUnit != nil {
		return admission(ownershipStandby, sharedResolution(built.config, *built.waitUnit, holding)), nil
	}
	if built.job == nil {
		return ownershipAdmission{}, errors.New("job output: ownership admission without a build")
	}
	// The deciding ownership read: only this read installs a shared job.
	if unit, shared := built.job.OwnershipUnit(); shared && !dcjc.factory.ownershipDecides(id, unit) {
		return admission(ownershipStandby, sharedResolution(built.config, unit, holding)), nil
	}
	return admission(ownershipCommit, builtResolution(built.config, *built.job)), nil
}

// resharedSinceBuild reports whether the vnode a built job reports into
// changed how its jobs are shared since the build. Without a gate nothing is
// shared.
func (dcjc *DynCfgJobController) resharedSinceBuild(h *nodeHolding) bool {
	if h == nil || h.vnode == "" || dcjc.ownershipGate() == nil {
		return false
	}
	now, _ := dcjc.vnodeOwnershipNow(h.vnode)
	return h.reshared(now)
}
