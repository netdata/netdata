// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipgate

import (
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"gopkg.in/yaml.v2"
)

// Run is the gate as one run generation of the job manager sees it. Every
// mutation from a run that is no longer current is ignored, so a retiring
// run cannot change what its successor registered.
//
// Wait, Installed, Stopped, Remove and the commit returned by
// PrepareJobChange run on the run's kernel, in the apply of the transaction
// that commits the outcome.
type Run struct {
	gate    *Gate
	checker Checker // guarded by gate.mu

	// Guarded by gate.mu.
	started    time.Time
	seen       map[string]struct{} // shared jobs the run's job graph holds
	reconciled bool
}

// Bind sets the run's ownership checker.
func (r *Run) Bind(checker Checker) {
	r.gate.mu.Lock()
	r.checker = checker
	r.gate.mu.Unlock()
}

// currentLocked reports whether r is the gate's current run.
func (r *Run) currentLocked() bool { return r.gate.run == r }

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

// Decide is Collects for the deciding read of an installing transaction. It
// also marks the job as shown in the current run, so reload reconciliation
// cannot drop the registration between this read and the Installed apply.
func (r *Run) Decide(id string, unit ownershipunit.Unit) bool {
	g := r.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	reg := g.jobs[id]
	if reg == nil || !sameUnit(reg.unit, unit) {
		return false
	}
	if r.currentLocked() && r.seen != nil {
		r.seen[id] = struct{}{}
	}
	decision, ok := g.consumer.Decision(id)
	return ok && decision.Collect
}

// Wait registers unit for the job and reports whether it collects now.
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
	if !r.currentLocked() {
		return false, ""
	}
	reg := g.jobs[id]
	if reg == nil {
		reg = &registration{}
		g.jobs[id] = reg
	}
	reg.unit, reg.installed = unit, false
	decision := g.consumer.Set(id, g.wire(unit))
	g.consumer.SetCollecting(id, false)
	warning = g.warningLocked(reg, decision)
	if r.seen != nil {
		r.seen[id] = struct{}{}
	}
	return decision.Collect, warning
}

// Granted reports the decision of the job's registered unit.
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

// Installed records that a runtime of the registered job is installed.
func (r *Run) Installed(id string) { r.setInstalled(id, true) }

// Stopped records that the job's runtime is no longer installed.
func (r *Run) Stopped(id string) { r.setInstalled(id, false) }

func (r *Run) setInstalled(id string, installed bool) {
	g := r.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	reg := g.jobs[id]
	if !r.currentLocked() || reg == nil || reg.installed == installed {
		return
	}
	reg.installed = installed
	g.consumer.SetCollecting(id, installed)
}

// Remove drops the job's registration.
func (r *Run) Remove(id string) {
	g := r.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.currentLocked() {
		g.removeLocked(id)
	}
}

func (g *Gate) removeLocked(id string) {
	if _, ok := g.jobs[id]; !ok {
		return
	}
	delete(g.jobs, id)
	g.consumer.Remove(id)
}

// PrepareJobChange follows the run's job graph. A job that is removed,
// disabled, or whose configuration can no longer be shared releases its
// registration; a live job that can be shared is kept by reload
// reconciliation. A job with no registration has nothing to follow: only
// Wait registers, on the job's lane after its change commits.
func (r *Run) PrepareJobChange(id string, postimage *dyncfg.GraphConfig) (func(), error) {
	g := r.gate
	g.mu.Lock()
	_, registered := g.jobs[id]
	g.mu.Unlock()
	if !registered {
		return noJobChange, nil
	}
	keep := postimage != nil && postimage.Status != dyncfg.StatusDisabled.String() && shareable(postimage.Payload)
	return func() {
		g := r.gate
		g.mu.Lock()
		defer g.mu.Unlock()
		if !r.currentLocked() {
			return
		}
		if !keep {
			g.removeLocked(id)
			if r.seen != nil {
				delete(r.seen, id)
			}
			return
		}
		if r.seen != nil {
			r.seen[id] = struct{}{}
		}
	}, nil
}

func noJobChange() {}

// shareable reports whether a job configuration can be shared: it sets the
// high availability option or reports into a vnode. Such a job has an
// ownership dependency; whether it is shared is known at construction.
func shareable(payload []byte) bool {
	var config struct {
		HA    any    `yaml:"ha"`
		Vnode string `yaml:"vnode"`
	}
	if err := yaml.Unmarshal(payload, &config); err != nil {
		return true // keep the registration; the job's next build decides
	}
	return config.HA != nil || config.Vnode != ""
}
