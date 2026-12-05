// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

type acceptedActivationToken struct {
	run        uint64
	generation uint64
	uid        string
	work       candidateWorkToken
}

type acceptedActivationSpec struct {
	config         confgroup.Config
	dependencies   []activationDependency
	work           *candidateWork
	preparationErr error
}

func (cmf *ConfigModuleFactory) newAcceptedActivationSpec(config confgroup.Config) (acceptedActivationSpec, error) {
	if config == nil || config.FullName() == "" || config.UID() == "" {
		return acceptedActivationSpec{}, errors.New("job output: invalid accepted activation config")
	}
	cloned, err := config.Clone()
	if err != nil {
		return acceptedActivationSpec{}, err
	}
	keys, err := cmf.dependencyKeys(cloned)
	if err != nil {
		return acceptedActivationSpec{}, err
	}
	return acceptedActivationSpec{
		config:       cloned,
		dependencies: keys,
	}, nil
}

type acceptedActivationAttempt struct {
	spec        acceptedActivationSpec
	token       acceptedActivationToken
	stage       *preparedJobCandidate
	err         error
	applied     *atomic.Bool
	transferred *atomic.Bool
}

func (attempt acceptedActivationAttempt) valid() bool {
	return attempt.spec.config != nil &&
		attempt.spec.config.FullName() != "" &&
		attempt.token.run != 0 &&
		attempt.token.generation != 0 &&
		attempt.token.uid != "" &&
		attempt.applied != nil &&
		(attempt.stage != nil) != (attempt.err != nil)
}

func (attempt acceptedActivationAttempt) markApplied() func() {
	return func() {
		attempt.applied.Store(true)
	}
}

type acceptedActivationPlanner func(acceptedActivationAttempt) (jobmgr.WorkPlan, error)

type acceptedActivationState uint8

const (
	acceptedActivationStaging acceptedActivationState = iota + 1
	acceptedActivationTerminal
)

type acceptedActivationEntry struct {
	execution        uint64 // transport completion identity, independent of policy authority
	spec             acceptedActivationSpec
	token            acceptedActivationToken
	state            acceptedActivationState
	stage            *preparedJobCandidate
	cancel           chan struct{}
	wake             chan struct{}
	waiting          bool
	release          <-chan struct{}
	controllerResume bool
	ownership        bool // the wait is for the ownership dependency
}

type acceptedActivationIndex struct {
	mu sync.Mutex
	wg sync.WaitGroup

	dependencies activationDependencyIndex
	entries      map[string]*acceptedActivationEntry
	factory      *Factory
	commands     jobmgr.PreparedCommandPort
	plan         acceptedActivationPlanner
	failure      func(error)
	run          uint64
	generation   uint64
	bound        bool
	closed       bool
	failed       bool
	terminalErr  error
	stop         chan struct{}
	done         chan struct{}
	validWork    func(string, candidateWorkToken) bool
	resumeWork   func(string, candidateWorkToken)
}

func newAcceptedActivationIndex() *acceptedActivationIndex {
	return &acceptedActivationIndex{
		entries: make(map[string]*acceptedActivationEntry),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
}

func (aai *acceptedActivationIndex) bind(
	factory *Factory,
	commands jobmgr.PreparedCommandPort,
	plan acceptedActivationPlanner,
	run uint64,
	failure func(error),
) error {
	if aai == nil || factory == nil || commands == nil || plan == nil || run == 0 || failure == nil {
		return errors.New("job output: invalid accepted activation binding")
	}
	aai.mu.Lock()
	if aai.bound || aai.closed {
		aai.mu.Unlock()
		return errors.New("job output: accepted activations already bound")
	}
	aai.factory = factory
	aai.commands = commands
	aai.plan = plan
	aai.failure = failure
	aai.run = run
	aai.bound = true
	aai.mu.Unlock()
	go aai.join()
	return nil
}

// startExecution consumes stage, including when registration is no longer possible.
func (aai *acceptedActivationIndex) startExecution(
	spec acceptedActivationSpec,
	release <-chan struct{},
	stage *preparedJobCandidate,
) {
	defer func() { stage.Release() }()
	if aai == nil || spec.config == nil || spec.config.FullName() == "" || spec.config.UID() == "" {
		return
	}
	id := spec.config.FullName()
	aai.mu.Lock()
	if !aai.bound || aai.closed || aai.failed {
		aai.mu.Unlock()
		return
	}
	if current := aai.entries[id]; current != nil &&
		spec.work != nil && current.token.work == spec.work.Token &&
		stage == nil {
		aai.mu.Unlock()
		return
	}
	if spec.work == nil || spec.work.Token.Run != aai.run {
		aai.mu.Unlock()
		return
	}
	aai.generation++
	if aai.generation == 0 {
		aai.mu.Unlock()
		aai.fail(errors.New("job output: activation execution sequence wrapped"))
		return
	}
	entry := &acceptedActivationEntry{
		execution: aai.generation,
		spec:      spec,
		token: acceptedActivationToken{
			run:        aai.run,
			generation: spec.work.Token.Attempt,
			uid:        spec.config.UID(),
			work:       spec.work.Token,
		},
		state:   acceptedActivationStaging,
		stage:   stage,
		cancel:  make(chan struct{}),
		wake:    make(chan struct{}, 1),
		release: release,
	}
	previous := aai.detachLocked(id)
	aai.entries[id] = entry
	stage = nil // the entry now owns the retained candidate
	aai.dependencies.replace(id, spec.dependencies, entry.wake)
	aai.wg.Add(1)
	aai.mu.Unlock()
	releaseAcceptedActivationStage(previous, jobmgr.ErrProcessAttemptSuperseded)
	go aai.runEntry(id, entry)
}

func (dcjc *DynCfgJobController) ActivationEnabled(id string) bool {
	if dcjc == nil || dcjc.candidates == nil {
		return false
	}
	record := dcjc.candidates.view(id)
	return record != nil && record.Enablement == candidateEnabled && record.Binding != nil &&
		record.Binding.Health == dyncfg.StatusAccepted && (record.Active != nil || record.Proposal != nil)
}

func (aai *acceptedActivationIndex) runEntry(id string, entry *acceptedActivationEntry) {
	defer aai.wg.Done()
	if entry.release != nil {
		select {
		case <-entry.release:
		case <-entry.cancel:
			return
		case <-aai.stop:
			return
		}
	}
	for sequence := uint64(1); ; sequence++ {
		// A notification consumed here precedes the next lookup. Later events
		// stay queued, including changes during candidate preparation.
		select {
		case <-entry.wake:
		default:
		}
		if !aai.runAttempt(id, entry, sequence) {
			return
		}
		aai.mu.Lock()
		if aai.entries[id] != entry {
			aai.mu.Unlock()
			return
		}
		waiting, release := entry.waiting, entry.release
		entry.stage = nil
		aai.mu.Unlock()
		if !waiting {
			aai.settle(id, entry.token)
			return
		}
		// Dependency events cannot release physical containment. Keep their
		// buffered notification until the exact occupied identity has joined.
		var wake <-chan struct{}
		if release == nil {
			wake = entry.wake
		}
		select {
		case <-wake:
		case <-release:
		case <-entry.cancel:
			return
		case <-aai.stop:
			return
		}
		aai.mu.Lock()
		if aai.entries[id] != entry {
			aai.mu.Unlock()
			return
		}
		if entry.controllerResume {
			resume := aai.resumeWork
			aai.mu.Unlock()
			if resume != nil {
				resume(id, entry.token.work)
			}
			return
		}
		entry.state = acceptedActivationStaging
		entry.waiting = false
		entry.release = nil
		aai.mu.Unlock()
	}
}

// waitFor retains the same committed config authority through a dependency or
// physical-release wait. It runs only after the waiting postimage commits.
func (aai *acceptedActivationIndex) waitFor(id string, token acceptedActivationToken, release <-chan struct{}) {
	aai.mu.Lock()
	defer aai.mu.Unlock()
	if entry := aai.entries[id]; entry != nil && entry.token == token {
		entry.waiting = true
		entry.release = release
	}
}

func (aai *acceptedActivationIndex) waitForController(id string, token acceptedActivationToken, release <-chan struct{}) {
	aai.mu.Lock()
	defer aai.mu.Unlock()
	if entry := aai.entries[id]; entry != nil && entry.token == token {
		entry.waiting, entry.release, entry.controllerResume = true, release, true
	}
}

// waitForOwnership parks the activation on the ownership dependency. It
// reports whether the exact activation is still current.
func (aai *acceptedActivationIndex) waitForOwnership(id string, token acceptedActivationToken) bool {
	aai.mu.Lock()
	defer aai.mu.Unlock()
	entry := aai.entries[id]
	if entry == nil || entry.token != token {
		return false
	}
	entry.waiting, entry.release, entry.controllerResume, entry.ownership = true, nil, true, true
	return true
}

// ownershipWaiting reports whether the job's activation waits for ownership.
func (aai *acceptedActivationIndex) ownershipWaiting(id string) bool {
	if aai == nil {
		return false
	}
	aai.mu.Lock()
	defer aai.mu.Unlock()
	entry := aai.entries[id]
	return entry != nil && entry.waiting && entry.ownership
}

// NotifyDependencyChanged wakes enabled jobs waiting for a named dependency.
func (dcjc *DynCfgJobController) NotifyDependencyChanged(kind, name string) {
	if dcjc != nil && dcjc.scheduler != nil && dcjc.scheduler.accepted != nil {
		dcjc.scheduler.accepted.dependencies.notify(kind, name)
	}
}

func (aai *acceptedActivationIndex) runAttempt(id string, entry *acceptedActivationEntry, sequence uint64) bool {
	aai.mu.Lock()
	if aai.closed || aai.failed || aai.entries[id] != entry || entry.state != acceptedActivationStaging {
		aai.mu.Unlock()
		return false
	}
	stage := entry.stage
	aai.mu.Unlock()
	if entry.spec.work == nil || aai.validWork != nil && !aai.validWork(id, entry.spec.work.Token) {
		return false
	}
	stageErr := entry.spec.preparationErr
	if stage == nil && stageErr == nil {
		// Resume permission does not imply physical release. Probe only when
		// promotion can reuse the result instead of discarding it as busy.
		runtimeID := jobAttemptIdentity(jobmgr.ProcessAttemptJobRuntime, id)
		if released, exists := aai.factory.config.Attempts.ProcessAttemptReleased(runtimeID); exists &&
			(entry.spec.work == nil || !entry.spec.work.Tentative) {
			select {
			case <-released:
			case <-entry.cancel:
				return false
			case <-aai.stop:
				return false
			}
		}
		stage, stageErr = aai.factory.newCandidate(entry.spec.config)
	}
	aai.mu.Lock()
	if aai.closed || aai.failed || aai.entries[id] != entry || entry.state != acceptedActivationStaging {
		aai.mu.Unlock()
		releaseAcceptedActivationStage(stage, jobmgr.ErrProcessAttemptSuperseded)
		return false
	}
	entry.stage = stage
	aai.mu.Unlock()

	if stage != nil {
		stage.Start()
		select {
		case <-stage.Ready():
		case <-entry.cancel:
			releaseAcceptedActivationStage(stage, jobmgr.ErrProcessAttemptSuperseded)
			return false
		case <-aai.stop:
			releaseAcceptedActivationStage(stage, context.Canceled)
			return false
		}
	}

	aai.mu.Lock()
	if aai.closed || aai.failed || aai.entries[id] != entry || entry.state != acceptedActivationStaging {
		aai.mu.Unlock()
		releaseAcceptedActivationStage(stage, jobmgr.ErrProcessAttemptSuperseded)
		return false
	}
	entry.state = acceptedActivationTerminal
	plan := aai.plan
	commands := aai.commands
	attempt := acceptedActivationAttempt{
		spec:        entry.spec,
		token:       entry.token,
		stage:       stage,
		err:         stageErr,
		applied:     &atomic.Bool{},
		transferred: &atomic.Bool{},
	}
	aai.mu.Unlock()

	if stage != nil {
		defer func() {
			if !attempt.transferred.Load() {
				stage.Release()
			}
		}()
	}
	work, err := plan(attempt)
	if err == nil {
		err = commands.SubmitPreparedAndWait(context.Background(), jobmgr.Request{
			UID: fmt.Sprintf(
				"jobmgr-accepted-activation-%d-%d-%d-%d",
				entry.token.run,
				entry.token.generation,
				entry.execution,
				sequence,
			),
			LaneKey: id,
			Source:  lifecycle.SourceJobManager,
			Route:   "internal/jobs/accepted-activation",
		}, work)
	}
	if err == nil {
		return true
	}
	if lifecycle.ContainsOnlyCurrentStoppingRejections(err, entry.token.run) ||
		jobmgr.ContainsOnlyErrorLeaves(err, jobmgr.ErrProcessAttemptRetired, jobmgr.ErrProcessAttemptStopped) {
		aai.settle(id, entry.token)
		return false
	}
	aai.failAttempt(id, entry.token, attempt.applied.Load(), err)
	return false
}

func (aai *acceptedActivationIndex) isCurrent(id string, token acceptedActivationToken) bool {
	if aai == nil || id == "" || token.run == 0 || token.generation == 0 || token.uid == "" {
		return false
	}
	aai.mu.Lock()
	defer aai.mu.Unlock()
	entry := aai.entries[id]
	return entry != nil && entry.token == token && entry.state == acceptedActivationTerminal
}

func (aai *acceptedActivationIndex) currentToken(id string) (acceptedActivationToken, bool) {
	aai.mu.Lock()
	defer aai.mu.Unlock()
	entry := aai.entries[id]
	if entry == nil {
		return acceptedActivationToken{}, false
	}
	return entry.token, true
}

func (aai *acceptedActivationIndex) settle(id string, token acceptedActivationToken) {
	if aai == nil || id == "" || token.generation == 0 {
		return
	}
	aai.mu.Lock()
	entry := aai.entries[id]
	if entry == nil || entry.token != token {
		aai.mu.Unlock()
		return
	}
	stage := aai.detachLocked(id)
	aai.mu.Unlock()
	releaseAcceptedActivationStage(stage, nil)
}

func (aai *acceptedActivationIndex) cancelUnless(id, keepUID string) {
	if aai == nil || id == "" {
		return
	}
	aai.mu.Lock()
	entry := aai.entries[id]
	if entry == nil || keepUID != "" && entry.token.uid == keepUID {
		aai.mu.Unlock()
		return
	}
	stage := aai.detachLocked(id)
	aai.mu.Unlock()
	releaseAcceptedActivationStage(stage, jobmgr.ErrProcessAttemptSuperseded)
}

func (aai *acceptedActivationIndex) detachLocked(id string) *preparedJobCandidate {
	entry := aai.entries[id]
	if entry == nil {
		return nil
	}
	delete(aai.entries, id)
	aai.dependencies.remove(id)
	close(entry.cancel)
	if entry.state == acceptedActivationTerminal {
		// The terminal worker exclusively owns the stage while its transaction
		// may consume it. Revocation only removes authority; the worker releases
		// the stage after that transaction settles.
		return nil
	}
	stage := entry.stage
	entry.stage = nil
	return stage
}

func releaseAcceptedActivationStage(stage *preparedJobCandidate, cause error) {
	if stage == nil {
		return
	}
	stage.Cancel(cause)
	stage.Release()
}

func (aai *acceptedActivationIndex) stopWorker() {
	if aai == nil {
		return
	}
	aai.mu.Lock()
	if aai.closed {
		aai.mu.Unlock()
		return
	}
	aai.closed = true
	stages := make([]*preparedJobCandidate, 0, len(aai.entries))
	for id := range aai.entries {
		stages = append(stages, aai.detachLocked(id))
	}
	close(aai.stop)
	aai.mu.Unlock()
	for _, stage := range stages {
		releaseAcceptedActivationStage(stage, context.Canceled)
	}
}

func (aai *acceptedActivationIndex) wait(ctx context.Context) error {
	if aai == nil || ctx == nil {
		return errors.New("job output: invalid accepted activation wait")
	}
	aai.mu.Lock()
	bound := aai.bound
	done := aai.done
	aai.mu.Unlock()
	if !bound {
		return nil
	}
	select {
	case <-done:
		return aai.terminalError()
	case <-ctx.Done():
		return errors.Join(ctx.Err(), aai.terminalError())
	}
}

func (aai *acceptedActivationIndex) terminalError() error {
	aai.mu.Lock()
	defer aai.mu.Unlock()
	return aai.terminalErr
}

func (aai *acceptedActivationIndex) join() {
	<-aai.stop
	aai.wg.Wait()
	close(aai.done)
}

func (aai *acceptedActivationIndex) fail(err error) {
	aai.failAttempt("", acceptedActivationToken{}, true, err)
}

func (aai *acceptedActivationIndex) failAttempt(
	id string,
	token acceptedActivationToken,
	applied bool,
	err error,
) {
	if aai == nil || err == nil {
		return
	}
	aai.mu.Lock()
	if aai.failed {
		aai.mu.Unlock()
		return
	}
	entry := aai.entries[id]
	if !applied && (entry == nil || entry.token != token) {
		aai.mu.Unlock()
		return
	}
	aai.failed = true
	aai.terminalErr = errors.Join(aai.terminalErr, err)
	failure := aai.failure
	stages := make([]*preparedJobCandidate, 0, len(aai.entries))
	if !aai.closed {
		aai.closed = true
		for currentID := range aai.entries {
			stages = append(stages, aai.detachLocked(currentID))
		}
		close(aai.stop)
	}
	aai.mu.Unlock()
	for _, stage := range stages {
		releaseAcceptedActivationStage(stage, err)
	}
	if failure != nil {
		failure(err)
	}
}

func (dcjc *DynCfgJobController) planAcceptedActivation(
	attempt acceptedActivationAttempt,
) (jobmgr.WorkPlan, error) {
	if dcjc == nil || !attempt.valid() || attempt.spec.config.FullName() == "" {
		return jobmgr.WorkPlan{}, errors.New("job output: invalid accepted activation plan")
	}
	return jobmgr.WorkPlan{
		Claims:              []string{DynCfgJobGraphClaim},
		NoResponse:          true,
		YieldClaimOnPrepare: DynCfgJobGraphClaim,
		Transaction: &jobmgr.ResourceTransactionPlan{
			ID:                attempt.spec.config.FullName(),
			AllocateSuccessor: true,
			Permit:            lifecycle.NewJobLongLivedPlan(),
			Prepare: func(
				ctx context.Context,
				current lifecycle.ReadyResource,
				scope lifecycle.ResourceTransactionScope,
				permit lifecycle.LongLivedPermit,
			) (lifecycle.PreparedResourceTransaction, error) {
				return dcjc.prepareAcceptedActivation(ctx, attempt, current, scope, permit)
			},
		},
	}, nil
}

func (dcjc *DynCfgJobController) prepareAcceptedActivation(
	ctx context.Context, attempt acceptedActivationAttempt, current lifecycle.ReadyResource,
	scope lifecycle.ResourceTransactionScope, permit lifecycle.LongLivedPermit,
) (lifecycle.PreparedResourceTransaction, error) {
	return dcjc.prepareControllerActivation(ctx, attempt, current, scope, permit)
}

// A missing owner means release won the race with registration.
func (dcjc *DynCfgJobController) activationRelease(
	id string,
	namespace jobmgr.ProcessAttemptNamespace,
) <-chan struct{} {
	if release, ok := dcjc.factory.config.Attempts.ProcessAttemptReleased(jobAttemptIdentity(namespace, id)); ok {
		return release
	}
	released := make(chan struct{})
	close(released)
	return released
}

func composeProbeFailureAfterApply(
	first func(*autoDetectionFailure),
	second func(),
) func(*autoDetectionFailure) {
	return func(failure *autoDetectionFailure) {
		if first != nil {
			first(failure)
		}
		if second != nil {
			second()
		}
	}
}
