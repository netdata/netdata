// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipgate

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// Run is the gate as one run generation of the job manager sees it. Every
// mutation from a run that is no longer current is ignored, so a retiring
// run cannot change what its successor registered.
//
// Reconcile, Wait, Installed and Stopped run on the run's kernel, in the
// apply of the transaction that commits the outcome.
type Run struct {
	gate    *Gate
	checker Checker // guarded by gate.mu
}

// Claim is a job's registration as the gate holds it.
type Claim struct {
	Unit ownershipunit.Unit
	// Claimant identifies the configuration whose build resolved the unit.
	Claimant string
	// Deadline is zero for a held claim. A dormant claim, one that no known
	// claimant collects, ends at its deadline.
	Deadline time.Time
}

// Bind sets the run's ownership checker.
func (r *Run) Bind(checker Checker) {
	r.gate.mu.Lock()
	r.checker = checker
	r.gate.mu.Unlock()
}

// currentLocked reports whether r is the gate's current run.
func (r *Run) currentLocked() bool { return r.gate.run == r }

// Claim returns the job's registration: its unit, its claimant and whether
// it is dormant.
func (r *Run) Claim(id string) (unit ownershipunit.Unit, claimant string, dormant, ok bool) {
	g := r.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	reg := g.jobs[id]
	if reg == nil {
		return ownershipunit.Unit{}, "", false, false
	}
	return reg.unit, reg.claimant, !reg.deadline.IsZero(), true
}

// Reconcile makes the job's registration hold unit for claimant. A held
// claim registers or moves the unit and clears any deadline. A dormant claim
// only keeps an existing registration of the unit, with the deadline it has
// or one from now; it never registers a unit again, so a commit prepared
// before the deadline cannot extend it. A claim on the same unit with
// another node updates the registered node and keeps the decision. Applying
// the same claim again changes nothing.
func (r *Run) Reconcile(id string, unit ownershipunit.Unit, claimant string, dormant bool) {
	g := r.gate
	g.mu.Lock()
	if !r.currentLocked() {
		g.mu.Unlock()
		return
	}
	reg := g.jobs[id]
	if dormant {
		if reg == nil || !sameUnit(reg.unit, unit) {
			g.removeLocked(id)
			g.mu.Unlock()
			return
		}
		rearm := reg.deadline.IsZero()
		if rearm {
			reg.deadline = g.now().Add(DormantClaimGrace)
		}
		g.setNodeLocked(id, reg, unit)
		reg.claimant = claimant
		g.mu.Unlock()
		if rearm {
			g.signal()
		}
		return
	}
	reg = g.holdLocked(id, reg, unit)
	reg.claimant = claimant
	g.mu.Unlock()
}

// Hold registers a process component, such as a service discovery pipeline,
// as a candidate for unit under key, on the same consumer as the jobs. key
// MUST contain ':', which no job ID does (job names replace it), so holders
// and jobs never share a registration. wake is called by the gate worker,
// never under a gate lock, when the key's decision may have changed; it MUST
// NOT block. The component reads the decision with Granted, reports its
// runtime with Installed and Stopped, and ends the registration with
// Release. A registration the next run does not hold again is carried
// dormant and released at its deadline, as a job's claim is.
func (r *Run) Hold(key string, unit ownershipunit.Unit, wake func()) {
	g := r.gate
	g.mu.Lock()
	if !r.currentLocked() {
		g.mu.Unlock()
		return
	}
	g.markHolder(key, true) // before the consumer can report the key
	reg := g.holdLocked(key, g.jobs[key], unit)
	reg.holder, reg.wake = r, wake
	g.mu.Unlock()
}

// holdLocked registers or moves the unit of the registration under id and
// clears any deadline.
func (g *Gate) holdLocked(id string, reg *registration, unit ownershipunit.Unit) *registration {
	if reg == nil || !sameUnit(reg.unit, unit) {
		if reg == nil {
			reg = &registration{}
			g.jobs[id] = reg
		}
		reg.unit, reg.installed = unit, false
		g.consumer.Set(id, g.wire(unit))
		g.consumer.SetCollecting(id, false)
	} else {
		g.setNodeLocked(id, reg, unit)
	}
	reg.deadline = time.Time{}
	return reg
}

// Release drops the registration of a job or holder; the unit is released
// when no other job or holder holds it.
func (r *Run) Release(id string) {
	g := r.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.currentLocked() {
		g.removeLocked(id)
	}
}

// Collects reports whether the job holds unit and its member collects it.
func (r *Run) Collects(id string, unit ownershipunit.Unit) bool {
	g := r.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	reg := g.jobs[id]
	if reg == nil || !sameUnit(reg.unit, unit) {
		return false
	}
	decision, ok := g.consumer.Decision(id)
	return ok && decision.Collect
}

// Decide is Collects for the deciding read of an installing transaction.
func (r *Run) Decide(id string, unit ownershipunit.Unit) bool { return r.Collects(id, unit) }

// Wait reports whether a job whose standby wait committed collects now. The
// commit registered unit; Wait warns when the unit collects without
// coordination.
func (r *Run) Wait(id string, unit ownershipunit.Unit) bool {
	collect, warning := r.wait(id, unit)
	if warning != "" {
		r.gate.log.Warning(warning)
	}
	return collect
}

func (r *Run) wait(id string, unit ownershipunit.Unit) (collect bool, warning string) {
	g := r.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	reg := g.jobs[id]
	if !r.currentLocked() || reg == nil || !sameUnit(reg.unit, unit) {
		return false, ""
	}
	if reg.installed {
		reg.installed = false
		g.consumer.SetCollecting(id, false)
	}
	decision, ok := g.consumer.Decision(id)
	if !ok {
		return false, ""
	}
	return decision.Collect, g.warningLocked(reg, decision)
}

// Granted reports the decision of the registered unit of a job or holder.
func (r *Run) Granted(id string) (collect, registered bool) {
	g := r.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.jobs[id] == nil {
		return false, false
	}
	decision, ok := g.consumer.Decision(id)
	return ok && decision.Collect, true
}

// Installed records that a runtime of the registered job is installed. A
// unit whose answer does not grant collection gets the job checked: a
// registration made by the installing commit after its claim expired can
// join a unit another job holds, whose answer reached only that job.
func (r *Run) Installed(id string) {
	if r.setInstalled(id, true) {
		r.gate.queueCheck(id)
	}
}

// Stopped records that the job's runtime is no longer installed.
func (r *Run) Stopped(id string) { r.setInstalled(id, false) }

// setInstalled reports whether the job is installed on a unit that has an
// answer and does not collect.
func (r *Run) setInstalled(id string, installed bool) (check bool) {
	g := r.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	reg := g.jobs[id]
	if !r.currentLocked() || reg == nil || reg.installed == installed {
		return false
	}
	reg.installed = installed
	g.consumer.SetCollecting(id, installed)
	if !installed {
		return false
	}
	decision, ok := g.consumer.Decision(id)
	return ok && !decision.Collect && decision.Answer != ownership.StatusNone
}

// Recheck queues the ownership check of jobs whose unit may have changed
// with configuration they depend on, such as the jobs of an edited vnode. It
// never blocks. The worker submits each check whether or not the job is
// registered: the check compares the installed job with its configuration.
func (r *Run) Recheck(ids ...string) {
	g := r.gate
	g.mu.Lock()
	if !r.currentLocked() {
		g.mu.Unlock()
		return
	}
	for _, id := range ids {
		g.checks[id] = struct{}{}
	}
	g.mu.Unlock()
	g.signal()
}

// setNodeLocked registers the node of unit, the unit reg holds, when it
// changed. The consumer keeps the unit's decision and the job's report.
func (g *Gate) setNodeLocked(id string, reg *registration, unit ownershipunit.Unit) {
	if reg.unit.Node == unit.Node {
		return
	}
	reg.unit = unit
	g.consumer.Set(id, g.wire(unit))
}

func (g *Gate) removeLocked(id string) {
	reg, ok := g.jobs[id]
	if !ok {
		return
	}
	delete(g.jobs, id)
	g.consumer.Remove(id)
	if reg.holder != nil {
		g.markHolder(id, false)
	}
}
