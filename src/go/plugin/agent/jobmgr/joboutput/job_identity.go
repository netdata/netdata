// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// An output lane may have several distinct jobs. Only its incumbent has
// authority, candidate history, a graph record or an activation capability.
type jobIdentity struct {
	Module string
	Name   string
}

func configIdentity(config confgroup.Config) jobIdentity {
	return jobIdentity{Module: config.Module(), Name: config.Name()}
}

func (inv DiscoveredJobInventory) identity() jobIdentity {
	return jobIdentity{Module: inv.Module, Name: inv.Name}
}

// A contender retains only its latest immutable source facts, so actual
// withdrawal can admit the survivor even without another discovery event.
type competingJob struct {
	inventory DiscoveredJobInventory
	invalid   map[candidateKey]bool
}

func (r *candidateRecord) conflictsWith(id jobIdentity) bool {
	if r.Identity == (jobIdentity{}) {
		return len(r.competitors) != 0
	}
	return r.Identity != id
}

func (dcjc *DynCfgJobController) identityFailure(target dynCfgTarget, record dyncfg.GraphRecord, exists bool) dynCfgFailure {
	id := jobIdentity{Module: target.module, Name: target.name}
	// A temporary unlisting (for instance during stock retries) leaves the
	// controller as owner even when no graph entry is visible.
	c := dcjc.candidates
	c.mu.Lock()
	r := c.records[target.resourceID]
	conflict := r != nil && r.conflictsWith(id)
	c.mu.Unlock()
	if !conflict && (!exists || record.Module == id.Module && record.Name == id.Name) {
		return dynCfgFailure{}
	}
	if target.command == dyncfg.CommandAdd {
		return newDynCfgFailure(failureBadRequest, fmt.Sprintf("Collector output name %q conflicts with another job.", target.resourceID))
	}
	return newDynCfgFailure(failureNotFound, "config not found.")
}

func (r *candidateRecord) hasIndependentOwner() bool {
	return r.Restore.blocked() || r.Binding != nil && r.Binding.Config.SourceType() == confgroup.TypeDyncfg &&
		!r.entry(r.Binding.Key).SourceOwned
}

// A true withdrawal ends the entire job, including disabled intent, retry
// grants and waiters. Only the lane's replay fences and competitors survive.
func (d *candidateDelta) withdrawIdentity() {
	old := d.after
	next := prepareCandidateRecord(nil)
	next.Revision = old.Revision
	next.InventoryReceipt = old.InventoryReceipt
	next.Inventory.Version = old.Inventory.Version
	next.Inventory.FullName = d.name
	next.Restore.revision = old.Restore.revision
	next.competitors = old.competitors
	d.after = next
	d.Decision = candidateDecision{
		Remove: d.Decision.Remove || old.Binding != nil && old.Binding.Listed,
		Revoke: true,
	}
}

func (r *candidateRecord) observeCompetitor(inv DiscoveredJobInventory, invalid map[candidateKey]bool) {
	id := inv.identity()
	job := competingJob{inventory: inv}
	if len(invalid) != 0 {
		for _, candidate := range inv.Candidates {
			key := candidateIdentity(candidate)
			if invalid[key] {
				if job.invalid == nil {
					job.invalid = make(map[candidateKey]bool)
				}
				job.invalid[key] = true
			}
		}
	}
	// Invalid metadata preserves an incumbent's source slot but cannot
	// acquire a lane or displace another job in a simultaneous observation.
	if len(job.invalid) == len(inv.Candidates) {
		delete(r.competitors, id)
		return
	}
	if r.competitors == nil {
		r.competitors = make(map[jobIdentity]competingJob)
	}
	r.competitors[id] = job
}

// Selection happens once, after all observations in the output lane. The
// order of two newly discovered identities cannot pick a winner.
func (c *candidateController) admitSoleJob(d *candidateDelta) bool {
	r := d.after
	if r.Identity != (jobIdentity{}) || len(r.competitors) != 1 {
		return false
	}
	for id, job := range r.competitors {
		r.Identity = id
		r.competitors = nil
		version := r.Inventory.Version
		c.foldInventory(d, job.inventory, job.invalid)
		r.Inventory.Version = version
	}
	return true
}

func (dcjc *DynCfgJobController) observeOutputConflict(delta *candidateDelta) {
	r := delta.after
	if delta.Decision.Ignored || len(r.competitors) == 0 {
		return
	}
	var jobs []string
	for id := range r.competitors {
		jobs = append(jobs, dcjc.configID(id.Module, id.Name))
	}
	slices.Sort(jobs)
	state := "no owner selected"
	if r.Identity != (jobIdentity{}) {
		state = "retained " + dcjc.configID(r.Identity.Module, r.Identity.Name)
	}
	jobmgr.ObserveDiagnostic(dcjc.diagnostics, jobmgr.DiagnosticEvent{
		Level:      jobmgr.DiagnosticWarning,
		Name:       "collector output name conflict",
		Resource:   delta.name,
		State:      state,
		Generation: dcjc.generation,
		Err:        fmt.Errorf("cannot start competing jobs: %s", strings.Join(jobs, ", ")),
	})
}

func (dcjc *DynCfgJobController) removeAndResolveConflict(
	ctx context.Context,
	record dyncfg.GraphRecord,
	current lifecycle.ReadyResource,
	scope lifecycle.ResourceTransactionScope,
	permit lifecycle.LongLivedPermit,
) (lifecycle.PreparedResourceTransaction, error) {
	delta, err := dcjc.candidates.prepareRemove(scope.ID, dcjc.scheduler.retries.now())
	if err != nil {
		return nil, err
	}
	postimage, err := candidateGraphBinding(scope.ID, delta.Decision.Binding)
	if err != nil {
		return nil, err
	}
	var cleanup lifecycle.TaskCleanup
	if postimage != nil {
		cleanup = dcjc.candidateProjectionCleanup(scope.ID, postimage, delta)
	} else {
		cleanup = dcjc.configDeleteCleanup(dcjc.configID(record.Module, record.Name), scope.ID)
	}
	reply := adoptedReply(dyncfg.CommandRemove, "", jobFailure{})
	reply.candidate = delta
	return dcjc.prepareMutation(ctx, scope, current, nil, permit, resourceRemovalDisposition(current), postimage, reply, cleanup)
}

func (c *candidateController) foldJobs(d *candidateDelta, batch DiscoveredJobInventoryBatch, invalid map[candidateKey]bool) bool {
	d.after.competitors = maps.Clone(d.after.competitors)
	changed := false
	for _, inv := range batch.Observations {
		r := d.after
		r.Inventory.Version = inv.Version
		if inv.identity() != r.Identity {
			r.observeCompetitor(inv, invalid)
			continue
		}
		if len(inv.Sources) == 0 && !r.hasIndependentOwner() {
			d.withdrawIdentity()
			changed = true
			continue
		}
		if !reflect.DeepEqual(r.Inventory, inv) {
			c.foldInventory(d, inv, invalid)
			changed = true
		}
	}
	return c.admitSoleJob(d) || changed
}
