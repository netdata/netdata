// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"context"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"gopkg.in/yaml.v2"
)

func candidateGraphBinding(id string, binding *candidateBinding) (*dyncfg.GraphConfig, error) {
	if binding == nil || !binding.Listed {
		return nil, nil
	}
	payload, err := yaml.Marshal(binding.Config)
	if err != nil {
		return nil, err
	}
	return &dyncfg.GraphConfig{
		ID:      id,
		Module:  binding.Config.Module(),
		Name:    binding.Config.Name(),
		Status:  binding.Health.String(),
		Payload: payload,
	}, nil
}

type candidateDecisionOptions struct {
	lifecycle preparedJobConfigLifecycle
	restart   restartObservationTransition
	published dyncfg.Status // status frame to publish instead of the postimage status
}

func (dcjc *DynCfgJobController) prepareCandidateDecision(ctx context.Context, scope lifecycle.ResourceTransactionScope, current lifecycle.ReadyResource, permit lifecycle.LongLivedPermit, delta *candidateDelta, options ...candidateDecisionOptions) (lifecycle.PreparedResourceTransaction, error) {
	var option candidateDecisionOptions
	if len(options) > 0 {
		option = options[0]
	}
	var resume func()
	if before, after := delta.before, delta.after; current == nil && before != nil && before.Proposal != nil && before.Active != nil &&
		after.Proposal == nil && after.Active != nil && after.Active.Token == before.Active.Token && delta.Decision.Work == nil {
		// The source proposal displaced this executor without superseding its
		// admitted intent. Restore it through an acknowledged lane transaction.
		token := after.Active.Token
		resume = func() { dcjc.retainCandidateResume(scope.ID, token) }
	}
	if delta.Decision.Binding == nil && !delta.Decision.Remove {
		commit, err := dcjc.prepareCandidateCommit(delta, false, option.restart)
		if err != nil {
			return nil, err
		}
		if err := dcjc.verifyOwnership(delta); err != nil {
			return nil, err
		}
		return dcjc.noopWithAfterApply(scope, current, permit, noResponseResult(), composeAfterApply(commit, resume), dcjc.requestContender(delta))
	}
	postimage, err := candidateGraphBinding(scope.ID, delta.Decision.Binding)
	if err != nil {
		return nil, err
	}
	var cleanup lifecycle.TaskCleanup = func() error { return nil }
	if delta.after.Restore.blocked() {
		// The saved record keeps its repair route as a file reference appears or disappears.
		cleanup = dcjc.restorePublication(scope.ID, delta.after)
	} else if delta.Decision.Binding != nil && !delta.Decision.Binding.Listed {
		cleanup = dcjc.unlistCleanup(delta)
	} else if postimage == nil {
		if delta.before.unlisted() {
			old := delta.before.Identity
			cleanup = dcjc.configDeleteCleanup(dcjc.configID(old.Module, old.Name), scope.ID)
		} else if id := dcjc.externalID(scope.ID); id != "" {
			cleanup = dcjc.configDeleteCleanup(id, scope.ID)
		}
		delta.after.Restore.generation = ""
	} else {
		published := postimage
		if option.published != "" {
			copied := *postimage
			copied.Status = option.published.String()
			published = &copied
		}
		cleanup = dcjc.candidateProjectionCleanup(scope.ID, published, delta)
	}
	reply := internalReply()
	reply.candidate = delta
	reply.restart = option.restart
	if request := dcjc.requestContender(delta); request != nil {
		cleanup = joinDynCfgCleanups(cleanup, request)
	}
	return dcjc.prepareMutationAfterApplyAndFallback(ctx, scope, current, nil, permit, resourceRemovalDisposition(current), postimage, reply, cleanup, resume, option.lifecycle, nil, nil, nil)
}

func (dcjc *DynCfgJobController) candidateProjectionCleanup(id string, postimage *dyncfg.GraphConfig, delta *candidateDelta) lifecycle.TaskCleanup {
	// Passive source replacements need a registration to obtain daemon policy.
	previous, exists := dcjc.graph.Lookup(id)
	if !exists && delta.before != nil && (delta.before.Restore.blocked() || delta.before.unlisted()) {
		previous.Module, previous.Name = delta.before.Identity.Module, delta.before.Identity.Name
		exists = true
	}
	changed := exists && (previous.Module != postimage.Module || previous.Name != postimage.Name)
	if exists && !changed && !delta.before.unlisted() && delta.after.Enablement != candidatePassive &&
		delta.before != nil && delta.before.Binding != nil &&
		delta.after.Binding != nil && delta.before.Binding.Config.SourceType() == delta.after.Binding.Config.SourceType() &&
		delta.before.Binding.Config.Source() == delta.after.Binding.Config.Source() {
		return dcjc.configStatusCleanup(id, dyncfg.Status(postimage.Status))
	}
	config := delta.after.Binding.Config
	role := "publish"
	if dcjc.templates != nil {
		r := &delta.after.Restore
		switch {
		case delta.after.Enablement == candidatePassive:
			// A genuine passive binding always needs a new Agent decision.
			*r = candidateRestore{generation: dcjc.bindingGeneration(delta.after.Binding), revision: r.revision}
			role = "request"
		case r.generation == "" || delta.before.unlisted():
			// A retry can relist a previously authorized stock job.
			r.generation = dcjc.bindingGeneration(delta.after.Binding)
			r.selection = ""
		}
	}
	registration := restoreRegistration(delta.after.Restore.generation, role)
	create := dcjc.registrationCleanup(*postimage, config.SourceType(), config.Source(), dcjc.configType(dcjc.modules[config.Module()]), registration, false)
	if changed {
		return joinDynCfgCleanups(dcjc.configDeleteCleanup(dcjc.configID(previous.Module, previous.Name), id), create)
	}
	return create
}

// prepareCandidateCommit resolves dependency keys off-loop. Its returned hook
// only installs the prepared state and releases token-bearing executor effects.
func (dcjc *DynCfgJobController) prepareCandidateCommit(delta *candidateDelta, handoff bool, transitions ...restartObservationTransition) (func(), error) {
	if delta == nil {
		return nil, nil
	}
	var transition restartObservationTransition
	if len(transitions) > 0 {
		transition = transitions[0]
	}
	observe := dcjc.prepareRestartObservationCommit(delta, transition)
	reconcile := dcjc.prepareOwnershipClaim(delta)
	var spec acceptedActivationSpec
	if work := delta.Decision.Work; work != nil && !handoff {
		var err error
		spec, err = dcjc.configModules.newAcceptedActivationSpec(work.Config)
		if err != nil {
			// Invalid proposals are classified by their serialized completion, not
			// by the observational inventory transaction.
			spec = acceptedActivationSpec{
				config:         work.Config,
				preparationErr: err,
			}
		}
		spec.work = work
	}
	return func() {
		if !delta.apply() {
			delta.owner.mu.Lock()
			retired := delta.owner.closed
			delta.owner.mu.Unlock()
			if retired {
				return
			}
			dcjc.scheduler.accepted.fail(errors.New("job output: candidate transition lost its lane predecessor"))
			return
		}
		if delta.Decision.Ignored {
			return
		}
		observe()
		if reconcile != nil {
			reconcile()
		}
		id := delta.name
		if delta.Decision.Revoke {
			dcjc.scheduler.accepted.cancelUnless(id, "")
		}
		if wake := delta.Decision.Wake; wake != nil {
			dcjc.scheduler.retries.schedule(id, *wake)
		} else {
			dcjc.scheduler.retries.cancel(id)
		}
		if spec.work != nil {
			dcjc.scheduler.accepted.startExecution(spec, dcjc.activationRelease(id, jobmgr.ProcessAttemptJob), nil)
		}
	}, nil
}

// prepareControllerActivation accepts only current controller work. The
// executor's object identity and the controller token are independent fences.
func (dcjc *DynCfgJobController) prepareControllerActivation(ctx context.Context, attempt acceptedActivationAttempt, current lifecycle.ReadyResource, scope lifecycle.ResourceTransactionScope, permit lifecycle.LongLivedPermit) (transaction lifecycle.PreparedResourceTransaction, resultErr error) {
	defer func() {
		if ctx.Err() != nil || lifecycle.OwnershipRetained(resultErr) {
			return
		}
		var admission *configAdmissionError
		switch {
		case errors.As(resultErr, &admission):
			transaction, resultErr = dcjc.prepareControllerAdmissionFailure(ctx, attempt, current, scope, permit, resultErr)
		case errors.Is(resultErr, errStaleOwnership):
			// The commit's ownership no longer rests on the node index it
			// read: the job builds again.
			transaction, resultErr = dcjc.prepareControllerActivationError(ctx, attempt, current, scope, permit, classifyActivationError(resultErr))
		}
	}()
	work := attempt.spec.work
	state := dcjc.candidates.view(scope.ID)
	if work == nil || state == nil || !dcjc.candidates.valid(scope.ID, work.Token) || !dcjc.scheduler.accepted.isCurrent(scope.ID, attempt.token) {
		return dcjc.noop(scope, current, permit, noResponseResult())
	}
	config := work.Config
	if err := dcjc.validateCandidateMetadata(config); err != nil {
		return dcjc.prepareControllerActivationError(ctx, attempt, current, scope, permit, classifyActivationError(jobmgr.RejectProposal(err)))
	}
	if attempt.stage == nil {
		return dcjc.prepareControllerActivationError(ctx, attempt, current, scope, permit, classifyActivationError(attempt.err))
	}
	if work.Tentative || state.Binding == nil || state.Binding.Key != work.Token.Candidate {
		// A changed binding is admitted first: admission validation may yield
		// the job graph claim, and every outcome below decides after it.
		admitted, err := dcjc.admitActivationBinding(ctx, state, config)
		if err != nil {
			return nil, err
		}
		ctx = admitted
		result, err := attempt.stage.inspect()
		if err != nil {
			return dcjc.prepareControllerActivationError(ctx, attempt, current, scope, permit, classifyActivationError(err))
		}
		if result.err != nil {
			return dcjc.prepareControllerActivationError(ctx, attempt, current, scope, permit, classifyActivationError(result.err))
		}
		if result.failure != nil {
			return dcjc.prepareControllerProbeFailure(ctx, attempt, current, scope, permit, result.failure)
		}
		// The checked stage is handed off without repeating Init or Check.
		delta, err := dcjc.candidates.prepareOutcome(scope.ID, work.Token, candidateOutcome{
			Kind:   candidateAdmitted,
			Listed: true,
		}, dcjc.scheduler.retries.now())
		if err != nil {
			return nil, err
		}
		postimage, err := candidateGraphBinding(scope.ID, delta.Decision.Binding)
		if err != nil {
			return nil, err
		}
		reply := internalReply()
		reply.candidate = delta
		prepared, err := dcjc.prepareCandidateAdoption(ctx, scope, current, permit, attempt.stage, config, postimage, reply,
			dcjc.candidateProjectionCleanup(scope.ID, postimage, delta), attempt.markApplied())
		if err == nil && attempt.transferred != nil {
			attempt.transferred.Store(true)
		}
		var preflight *candidatePreflightError
		if errors.As(err, &preflight) {
			return dcjc.prepareControllerActivationError(ctx, attempt, current, scope, permit, classifyActivationError(err))
		}
		return prepared, err
	}
	successor, failure, err := dcjc.factory.prepareCandidate(scope.Successor, permit, attempt.stage)
	if err != nil {
		return dcjc.prepareControllerActivationError(ctx, attempt, current, scope, permit, classifyActivationError(err))
	}
	if failure != nil {
		return dcjc.prepareControllerProbeFailure(ctx, attempt, current, scope, permit, failure)
	}
	admission, err := dcjc.admitOwnership(scope.ID, builtOutcome{
		config: work.Config,
		job:    &successor.state.constructed,
	})
	if err != nil || admission.verdict != ownershipCommit {
		if rejectErr := rejectPreparedSuccessor(context.Background(), successor); rejectErr != nil {
			return nil, lifecycle.RetainOwnership(rejectErr)
		}
		if err != nil {
			return dcjc.prepareControllerActivationError(ctx, attempt, current, scope, permit, classifyActivationError(err))
		}
		return dcjc.prepareOwnershipAdmission(ctx, attempt, current, scope, permit, admission)
	}
	delta, err := dcjc.candidates.prepareOutcome(scope.ID, work.Token, candidateOutcome{
		Kind:      candidateAdmitted,
		Listed:    true,
		Ownership: admission.resolution,
	}, dcjc.scheduler.retries.now())
	if err != nil {
		return nil, rollbackSuccessorMutation(successor, err)
	}
	postimage, err := candidateGraphBinding(scope.ID, delta.Decision.Binding)
	if err != nil {
		return nil, rollbackSuccessorMutation(successor, err)
	}
	successor.state.continuation = work.Token
	reply := internalReply()
	reply.candidate = delta
	publication := dcjc.candidateProjectionCleanup(scope.ID, postimage, delta)
	return dcjc.prepareMutationWithActivationFallbacks(ctx, scope, current, successor, lifecycle.ResourceTransactionInstalled, postimage, reply,
		publication,
		composeAfterApply(
			func() { dcjc.installActivationRestart(attempt.token, scope.Successor) },
			attempt.markApplied(),
			dcjc.ownershipInstalled(scope.ID, successor),
		),
		activationFallbackPlan{
			postimage: postimage,
			cleanup:   publication,
			afterApply: func() {
				dcjc.scheduler.accepted.waitFor(scope.ID, attempt.token, dcjc.activationRelease(scope.ID, jobmgr.ProcessAttemptJobRuntime))
			},
		},
		activationFallbackPlan{
			postimage: postimage,
			cleanup:   dcjc.configStatusCleanup(scope.ID, dyncfg.StatusFailed),
		})
}

// Admission containment uses a separate identity from collector construction.
// Waiting on the job identity could immediately wake and spin while validation
// still owns its physical attempt; quarantine rejects only this exact proposal.
func (dcjc *DynCfgJobController) prepareControllerAdmissionFailure(ctx context.Context, attempt acceptedActivationAttempt, current lifecycle.ReadyResource, scope lifecycle.ResourceTransactionScope, permit lifecycle.LongLivedPermit, cause error) (lifecycle.PreparedResourceTransaction, error) {
	activation := classifyActivationError(cause)
	switch activation.kind {
	case activationFailureBusy, activationFailureDeadline:
		identity := jobTestAttemptIdentity(configOperationAdmit, attempt.spec.config)
		release, ok := dcjc.factory.config.Attempts.ProcessAttemptReleased(identity)
		if !ok {
			released := make(chan struct{})
			close(released)
			release = released
		}
		return dcjc.prepareControllerWait(ctx, attempt, current, scope, permit, cause, release)
	case activationFailureQuarantined:
		activation.kind = activationFailureProposal
		return dcjc.prepareControllerActivationError(ctx, attempt, current, scope, permit, activation)
	case activationFailureProposal:
		return dcjc.prepareControllerActivationError(ctx, attempt, current, scope, permit, activation)
	default:
		return nil, cause
	}
}

func (dcjc *DynCfgJobController) validateCandidateMetadata(config confgroup.Config) error {
	if config == nil || config.Module() == "" || config.Name() == "" {
		return errors.New("job output: discovered config has no identity")
	}
	if err := dyncfg.JobNameRuleStrict(config.Name()); err != nil {
		return err
	}
	creator, ok := dcjc.modules.Lookup(config.Module())
	if !ok {
		return errors.New("job output: discovered module is not registered")
	}
	if err := validateFactoryConfigIdentity(config, creator); err != nil {
		return err
	}
	if !netdataapi.ValidSingleQuotedProtocolField(config.Source()) || !netdataapi.ValidBareProtocolField(config.SourceType()) {
		return errors.New("job output: discovered config has invalid protocol metadata")
	}
	return nil
}

func (dcjc *DynCfgJobController) prepareControllerProbeFailure(ctx context.Context, attempt acceptedActivationAttempt, current lifecycle.ReadyResource, scope lifecycle.ResourceTransactionScope, permit lifecycle.LongLivedPermit, failure *autoDetectionFailure) (lifecycle.PreparedResourceTransaction, error) {
	config := attempt.spec.config
	if dcjc.configModules.activationWaitsForDependency(config, failure) {
		return dcjc.prepareControllerWait(ctx, attempt, current, scope, permit, failure, nil)
	}
	admission, err := dcjc.admitOwnership(scope.ID, builtOutcome{
		config:  attempt.spec.work.Config,
		failure: failure,
	})
	if err != nil {
		return dcjc.prepareControllerActivationError(ctx, attempt, current, scope, permit, classifyActivationError(err))
	}
	retry := failure.retryPolicy()
	listed := config.SourceType() != confgroup.TypeStock || failure.keepsFailedStockListed()
	delta, err := dcjc.candidates.prepareOutcome(scope.ID, attempt.spec.work.Token, candidateOutcome{
		Kind:      candidateFailed,
		Retry:     retry,
		Listed:    listed,
		Ownership: admission.resolution,
	}, dcjc.scheduler.retries.now())
	if err != nil {
		return nil, err
	}
	postimage, err := candidateGraphBinding(scope.ID, delta.Decision.Binding)
	if err != nil {
		return nil, err
	}
	transaction, err := dcjc.prepareCandidateDecision(ctx, scope, current, permit, delta, candidateDecisionOptions{
		lifecycle: preparedJobConfigLifecycle{
			identity: dcjc.postimageJobConfigLifecycleGraphState(postimage).identity,
			snapshot: failure.jobConfigLifecycle,
			failure:  failure.diagnosticFailure,
		},
		restart: restartObservationTransition{
			settlement: &activationRestartSettlement{
				work:   attempt.spec.work.Token,
				result: adoptedResult(dyncfg.CommandRestart, dyncfg.StatusFailed, collectorFailure(failure, "job restart failed: %v")),
			},
		},
	})
	if err != nil {
		return nil, err
	}
	return &candidateCompletionTransaction{
		PreparedResourceTransaction: transaction,
		applied:                     attempt.markApplied(),
	}, nil
}

func (dcjc *DynCfgJobController) prepareControllerActivationError(ctx context.Context, attempt acceptedActivationAttempt, current lifecycle.ReadyResource, scope lifecycle.ResourceTransactionScope, permit lifecycle.LongLivedPermit, activation activationFailure) (lifecycle.PreparedResourceTransaction, error) {
	err := activation.err
	if err == nil {
		return nil, errors.New("job output: activation lacks an outcome")
	}
	if lifecycle.OwnershipRetained(err) {
		return nil, err
	}
	if jobmgr.ContainsOnlyErrorLeaves(err, jobmgr.ErrProcessAttemptRetired, jobmgr.ErrProcessAttemptStopped, context.Canceled) {
		return dcjc.noop(scope, current, permit, noResponseResult())
	}
	if dcjc.configModules.activationWaitsForDependency(attempt.spec.config, err) {
		return dcjc.prepareControllerWait(ctx, attempt, current, scope, permit, err, nil)
	}
	if activation.rebuilds() {
		return dcjc.prepareControllerWait(ctx, attempt, current, scope, permit, err, dcjc.activationRelease(scope.ID, jobmgr.ProcessAttemptJob))
	}
	switch activation.kind {
	case activationFailureProposal:
		settlement := restartObservationTransition{
			settlement: &activationRestartSettlement{
				work:   attempt.spec.work.Token,
				result: rejectedResult(testFailure(err)),
			},
		}
		state := dcjc.candidates.view(scope.ID)
		if state != nil && state.Binding != nil {
			if !attempt.spec.work.Tentative && state.Binding.Key == attempt.spec.work.Token.Candidate {
				delta, prepareErr := dcjc.candidates.prepareOutcome(scope.ID, attempt.spec.work.Token, candidateOutcome{
					Kind:   candidateAdmittedInvalid,
					Listed: state.Binding.Listed,
				}, dcjc.scheduler.retries.now())
				if prepareErr != nil {
					return nil, prepareErr
				}
				postimage, prepareErr := candidateGraphBinding(scope.ID, delta.Decision.Binding)
				if prepareErr != nil {
					return nil, prepareErr
				}
				return dcjc.prepareCandidateDecision(ctx, scope, current, permit, delta, candidateDecisionOptions{
					lifecycle: preparedJobConfigLifecycle{
						identity: dcjc.postimageJobConfigLifecycleGraphState(postimage).identity,
						failure:  jobConfigFailure(err, "activation"),
					},
					restart: settlement,
				})
			}
		}
		delta, prepareErr := dcjc.candidates.prepareOutcome(scope.ID, attempt.spec.work.Token, candidateOutcome{
			Kind: candidateRejected,
		}, dcjc.scheduler.retries.now())
		if prepareErr != nil {
			return nil, prepareErr
		}
		prepared, prepareErr := dcjc.prepareCandidateDecision(ctx, scope, current, permit, delta, candidateDecisionOptions{
			restart: settlement,
		})
		if prepareErr != nil {
			return nil, prepareErr
		}
		return &candidateCompletionTransaction{
			PreparedResourceTransaction: prepared,
			applied: composeAfterApply(attempt.markApplied(), func() {
				jobmgr.ObserveDiagnostic(dcjc.diagnostics, jobmgr.DiagnosticEvent{
					Level:      jobmgr.DiagnosticWarning,
					Name:       "discovered collector proposal rejected",
					Resource:   scope.ID,
					State:      "rejected",
					Generation: dcjc.generation,
					Err:        jobmgr.RejectProposal(err),
				})
			}),
		}, nil
	case activationFailureDeadline:
		if attempt.spec.work.Tentative {
			return dcjc.prepareControllerBlocked(ctx, attempt, current, scope, permit, err, candidateBlockAcceptedWait)
		}
		return dcjc.prepareControllerBlocked(ctx, attempt, current, scope, permit, err, candidateBlockFailedRetry)
	case activationFailureTransient:
		return dcjc.prepareControllerProbeFailure(ctx, attempt, current, scope, permit, transientActivationFailure(attempt.spec.config, err))
	case activationFailureQuarantined:
		return dcjc.prepareControllerBlocked(ctx, attempt, current, scope, permit, err, candidateBlockQuarantined)
	default:
		return nil, err
	}
}

func (dcjc *DynCfgJobController) prepareControllerWait(ctx context.Context, attempt acceptedActivationAttempt, current lifecycle.ReadyResource, scope lifecycle.ResourceTransactionScope, permit lifecycle.LongLivedPermit, cause error, release <-chan struct{}) (lifecycle.PreparedResourceTransaction, error) {
	if unit, ok := ownershipWaitUnit(cause); ok && release == nil {
		admission, err := dcjc.admitOwnership(scope.ID, builtOutcome{
			config:   attempt.spec.work.Config,
			waitUnit: &unit,
		})
		if err != nil {
			return dcjc.prepareControllerActivationError(ctx, attempt, current, scope, permit, classifyActivationError(err))
		}
		return dcjc.prepareOwnershipAdmission(ctx, attempt, current, scope, permit, admission)
	}
	return dcjc.prepareDependencyWait(ctx, attempt, current, scope, permit, dependencyWait{cause: cause, release: release})
}

// dependencyWait is how a job's activation waits on a dependency.
type dependencyWait struct {
	cause error
	// release, when set, ends the wait instead of a dependency notification.
	release <-chan struct{}
	// resolution is what the wait tells the job's ownership claim.
	resolution ownershipResolution
	// restart answers a restart waiting for this activation; a dependency
	// wait answers none by default.
	restart restartObservationTransition
}

// prepareDependencyWait commits a job whose activation waits on a dependency.
func (dcjc *DynCfgJobController) prepareDependencyWait(ctx context.Context, attempt acceptedActivationAttempt, current lifecycle.ReadyResource, scope lifecycle.ResourceTransactionScope, permit lifecycle.LongLivedPermit, wait dependencyWait) (lifecycle.PreparedResourceTransaction, error) {
	admit := dcjc.configModules.activationWaitsForDependency(attempt.spec.config, wait.cause)
	resolution := wait.resolution
	resolution.rebuilding = classifyActivationError(wait.cause).rebuilds()
	delta, err := dcjc.candidates.prepareOutcome(scope.ID, attempt.spec.work.Token, candidateOutcome{
		Kind:         candidateWaiting,
		Listed:       true,
		AdmitWaiting: admit,
		Ownership:    resolution,
	}, dcjc.scheduler.retries.now())
	if err != nil {
		return nil, err
	}
	postimage, err := candidateGraphBinding(scope.ID, delta.Decision.Binding)
	if err != nil {
		return nil, err
	}
	prepared, err := dcjc.prepareCandidateDecision(ctx, scope, current, permit, delta, candidateDecisionOptions{
		lifecycle: preparedJobConfigLifecycle{
			identity: dcjc.postimageJobConfigLifecycleGraphState(postimage).identity,
			failure:  jobConfigFailure(wait.cause, "activation"),
		},
		restart: wait.restart,
	})
	if err != nil {
		return nil, err
	}
	park := func() { dcjc.scheduler.accepted.waitForController(scope.ID, attempt.token, wait.release) }
	return &candidateCompletionTransaction{
		PreparedResourceTransaction: prepared,
		applied:                     composeAfterApply(park, attempt.markApplied()),
	}, nil
}

func (dcjc *DynCfgJobController) prepareControllerBlocked(ctx context.Context, attempt acceptedActivationAttempt, current lifecycle.ReadyResource, scope lifecycle.ResourceTransactionScope, permit lifecycle.LongLivedPermit, cause error, block candidateBlockPolicy) (lifecycle.PreparedResourceTransaction, error) {
	retryAfter := transientActivationFailure(attempt.spec.config, cause).retryPolicy()
	delta, err := dcjc.candidates.prepareOutcome(scope.ID, attempt.spec.work.Token, candidateOutcome{
		Kind:   candidateFrameworkBlocked,
		Block:  block,
		Retry:  retryAfter,
		Listed: true,
	}, dcjc.scheduler.retries.now())
	if err != nil {
		return nil, err
	}
	postimage, err := candidateGraphBinding(scope.ID, delta.Decision.Binding)
	if err != nil {
		return nil, err
	}
	option := candidateDecisionOptions{
		lifecycle: preparedJobConfigLifecycle{
			identity: dcjc.postimageJobConfigLifecycleGraphState(postimage).identity,
			failure:  jobConfigFailure(cause, "activation"),
		},
	}
	if block != candidateBlockAcceptedWait {
		option.restart.settlement = &activationRestartSettlement{
			work:   attempt.spec.work.Token,
			result: rejectedResult(testFailure(cause)),
		}
	}
	prepared, err := dcjc.prepareCandidateDecision(ctx, scope, current, permit, delta, option)
	if err != nil {
		return nil, err
	}
	after := attempt.markApplied()
	if block == candidateBlockAcceptedWait {
		after = composeAfterApply(after, func() {
			dcjc.scheduler.accepted.waitForController(scope.ID, attempt.token, dcjc.activationRelease(scope.ID, jobmgr.ProcessAttemptJob))
		})
	}
	return &candidateCompletionTransaction{
		PreparedResourceTransaction: prepared,
		applied:                     after,
	}, nil
}

type candidateCompletionTransaction struct {
	lifecycle.PreparedResourceTransaction
	applied func()
}

func (t *candidateCompletionTransaction) Apply(ctx context.Context) (lifecycle.AppliedResourceTransaction, error) {
	applied, err := t.PreparedResourceTransaction.Apply(ctx)
	if err == nil {
		t.applied()
	}
	return applied, err
}

func (dcjc *DynCfgJobController) planAutoDetectionRetry(id string, token candidateWakeToken) (jobmgr.WorkPlan, error) {
	if dcjc == nil || id == "" {
		return jobmgr.WorkPlan{}, errors.New("job output: invalid candidate wake")
	}
	return jobmgr.WorkPlan{
		Claims:              []string{DynCfgJobGraphClaim},
		NoResponse:          true,
		YieldClaimOnPrepare: DynCfgJobGraphClaim,
		Transaction: &jobmgr.ResourceTransactionPlan{
			ID: id,
			Prepare: func(ctx context.Context, current lifecycle.ReadyResource, scope lifecycle.ResourceTransactionScope, permit lifecycle.LongLivedPermit) (lifecycle.PreparedResourceTransaction, error) {
				delta, err := dcjc.candidates.prepareWake(id, token, dcjc.scheduler.retries.now())
				if err != nil {
					return nil, err
				}
				return dcjc.prepareCandidateDecision(ctx, scope, current, permit, delta)
			},
		},
	}, nil
}

func (dcjc *DynCfgJobController) candidateFailure(err error) {
	dcjc.scheduler.accepted.fail(fmt.Errorf("job output: candidate continuation: %w", err))
}

// Only accepted public mutations create new exact-config intent. Internal
// transitions supply their already prepared capability explicitly.
func (dcjc *DynCfgJobController) prepareControlCandidate(id string, postimage *dyncfg.GraphConfig, reply jobReply) (*candidateDelta, error) {
	if reply.candidate != nil {
		return reply.candidate, nil
	}
	switch reply.command {
	case dyncfg.CommandDisable:
		return dcjc.candidates.prepareDisable(id)
	case dyncfg.CommandUpdate, dyncfg.CommandRestart:
		if postimage == nil {
			return nil, errors.New("job output: exact acceptance has no binding")
		}
		var config confgroup.Config
		if err := yaml.Unmarshal(postimage.Payload, &config); err != nil {
			return nil, err
		}
		status := dyncfg.Status(postimage.Status)
		enabled := status != dyncfg.StatusDisabled
		return dcjc.candidates.prepareAdoptExact(config, enabled, status, true, candidateRetryPolicy{}, dcjc.scheduler.retries.now())
	default:
		return nil, nil
	}
}
