// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"context"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

func savedChildGeneration(revision uint64) string {
	return fmt.Sprintf("s%d", revision)
}

// Both routes execute in the child lane. No collector operation is released
// until the graph, selected candidate and enabled intent commit together.
func (dcjc *DynCfgJobController) prepareRestore(
	ctx context.Context,
	request DynCfgJobRequest,
	target dynCfgTarget,
	current lifecycle.ReadyResource,
	scope lifecycle.ResourceTransactionScope,
	permit lifecycle.LongLivedPermit,
) (lifecycle.PreparedResourceTransaction, error) {
	wire := target.wire
	state := dcjc.candidates.view(scope.ID)
	registration := candidateRestore{
		generation:  wire.generation,
		revision:    wire.revision,
		disposition: restoreAdopted,
		policy:      wire.policy,
		selection:   wire.selection,
	}
	if wire.child {
		registration.generation = savedChildGeneration(wire.revision)
	}
	if state != nil && state.Restore.disposition != restorePending {
		registration.disposition = state.Restore.disposition
		if registration.policy == state.Restore.policy || registration.blocked() {
			// A retry may need to republish a child. Do not disturb live
			// work, a recovery pass, or its retry deadline.
			delta, err := dcjc.candidates.prepare(scope.ID)
			if err != nil {
				return nil, err
			}
			delta.after.Restore = registration
			var cleanup lifecycle.TaskCleanup
			if wire.child || wire.selection == "saved" || registration.blocked() {
				cleanup = dcjc.restorePublication(scope.ID, delta.after)
			} else if binding := delta.after.Binding; binding != nil && binding.Listed {
				cleanup = dcjc.configRestatementCleanup(scope.ID, binding.Health)
			}
			return dcjc.noopWithAfterApply(
				scope,
				current,
				permit,
				restoreResult(registration),
				dcjc.commitRegistration(delta),
				cleanup,
			)
		}
		// The Agent superseded a pending policy after its settings had
		// already committed. Enable or disable that binding in place.
		wire.selection = "current"
	}
	var delta *candidateDelta
	var err error
	enabled := wire.policy == "enabled"
	now := dcjc.scheduler.retries.now()
	switch wire.selection {
	case "saved":
		// The Agent stores JSON. Never interpret malformed saved JSON as YAML.
		request.ContentType = "application/json"
		config, invalid := dcjc.parseConfig(request, target.module, target.name)
		if invalid.valid {
			break
		}
		// Even a disabled job or a module without named dependencies
		// must pass contained structural validation. This never probes.
		if err := dcjc.runAdmission(ctx, config); err != nil {
			if ctx.Err() != nil || lifecycle.OwnershipRetained(err) {
				return nil, err
			}
			failure := classifyActivationError(err)
			if failure.rebuilds() || failure.kind == activationFailureDeadline {
				return dcjc.reject(scope, current, permit, jobFailure{class: failureUnavailable, message: validationBusyMessage})
			}
			break
		}
		ctx = context.WithValue(ctx, admittedBindingKey{}, jobConfigIdentity(config))
		if enabled {
			delta, err = dcjc.candidates.prepareExact(config, true, now)
		} else {
			delta, err = dcjc.candidates.prepareAdoptExact(config, false, dyncfg.StatusDisabled, true, candidateRetryPolicy{}, now)
		}
	case "file", "current":
		if state == nil || state.Binding == nil || !state.Binding.Listed && wire.selection != "current" {
			return dcjc.reject(scope, current, permit, unavailableRestore)
		}
		if enabled {
			delta, err = dcjc.candidates.prepareEnable(scope.ID, now)
		} else {
			delta, err = dcjc.candidates.prepareDisable(scope.ID)
		}
	}
	if err != nil {
		return nil, err
	}
	if delta == nil {
		// Keep any usable inactive reference for GET. A damaged saved
		// child without a reference still owns its ID for repair.
		delta, err = dcjc.candidates.prepareDisable(scope.ID)
		if err != nil {
			return nil, err
		}
		delta.after.Identity = jobIdentity{Module: target.module, Name: target.name}
		if binding := delta.after.Binding; binding != nil {
			binding.Health = dyncfg.StatusFailed
		}
		registration.disposition = restoreBlocked
	}
	delta.after.Restore = registration
	postimage, err := candidateGraphBinding(scope.ID, delta.after.Binding)
	if err != nil {
		return nil, err
	}
	reply := jobReply{command: commandRestore, candidate: delta}
	var cleanup lifecycle.TaskCleanup = func() error { return nil }
	if registration.blocked() || registration.selection == "saved" {
		cleanup = dcjc.restorePublication(scope.ID, delta.after)
	} else if postimage != nil {
		cleanup = dcjc.candidateProjectionCleanup(scope.ID, postimage, delta)
	}
	return dcjc.prepareMutation(
		ctx,
		scope,
		current,
		nil,
		permit,
		resourceRemovalDisposition(current),
		postimage,
		reply,
		cleanup,
	)
}

func (dcjc *DynCfgJobController) restorePublication(id string, state *candidateRecord) lifecycle.TaskCleanup {
	module, name := state.Identity.Module, state.Identity.Name
	status := dyncfg.StatusFailed
	sourceType, source := confgroup.TypeDyncfg, "unavailable"
	if b := state.Binding; b != nil {
		status = dcjc.restatedStatus(id, b.Health)
		sourceType, source = b.Config.SourceType(), b.Config.Source()
	}
	config := dyncfg.GraphConfig{ID: id, Module: module, Name: name, Status: status.String()}
	registration := restoreRegistration(state.Restore.generation, "publish")
	return dcjc.registrationCleanup(
		config,
		sourceType,
		source,
		dcjc.configType(dcjc.modules[module]),
		registration,
		state.Restore.blocked(),
	)
}

// commitRegistration updates only the decision receipt. Releasing executor
// effects here would rearm retries or interrupt a healthy incumbent.
func (dcjc *DynCfgJobController) commitRegistration(delta *candidateDelta) func() {
	return func() {
		if !delta.apply() && dcjc.candidates.view(delta.name) != nil {
			dcjc.scheduler.accepted.fail(fmt.Errorf("job output: lost registration for %s", delta.name))
		}
	}
}
