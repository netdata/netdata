// SPDX-License-Identifier: GPL-3.0-or-later

package functions

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

// functionStopGrace is how long a cut callback may keep running before its handler counts as stuck. A handler learns
// that its request has ended only from the cut. The slowest driver that cooperates is go-mssqldb: it waits up to 5s,
// and in one case twice, for SQL Server to confirm a cancel.
const functionStopGrace = 15 * time.Second

type functionBundleKind uint8

const (
	functionBundleAgent functionBundleKind = iota + 1
	functionBundleJob
)

// functionBundle owns one collector-created handler. Catalog generations hold
// cheap references; only the bundle's process owner runs physical cleanup.
type functionBundle struct {
	mu sync.Mutex

	kind           functionBundleKind
	module         string
	job            collectorapi.RuntimeJob
	handler        funcapi.MethodHandler
	methods        []funcapi.FunctionConfig
	availability   map[string]bool
	pollable       bool
	references     int
	retired        bool
	cleanupStart   bool
	cleanupErr     error
	cleanupDone    chan struct{}
	attempts       jobmgr.ProcessAttemptAuthority
	diagnostics    jobmgr.DiagnosticObserver
	identityKey    string
	resource       string
	target         uint64
	invocationID   uint64
	stuckCallbacks int  // cut callbacks still running after functionStopGrace
	crashed        bool // a callback panicked; the handler is not entered again
}

type functionAvailabilityPoll struct {
	attempt      jobmgr.ProcessAttempt
	workerResult <-chan functionAvailabilityResult
}

type functionAvailabilityResult struct {
	availability map[string]bool
	err          error
}

type functionCallback struct {
	bundle    *functionBundle
	completed bool
	stuck     bool
}

type functionInvocationResult struct {
	result lifecycle.SealedResult
	err    error
}

func (fb *functionBundle) bindContainment(
	attempts jobmgr.ProcessAttemptAuthority,
	diagnostics jobmgr.DiagnosticObserver,
	target uint64,
	key string,
	resource string,
) error {
	if fb == nil ||
		attempts == nil ||
		target == 0 ||
		key == "" ||
		resource == "" {
		return errors.New("jobmgr Function bundle: invalid containment binding")
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if fb.attempts != nil || fb.identityKey != "" || fb.target != 0 {
		return errors.New("jobmgr Function bundle: duplicate containment binding")
	}
	fb.attempts = attempts
	fb.diagnostics = diagnostics
	fb.identityKey = key
	fb.resource = resource
	fb.target = target
	return nil
}

func (fb *functionBundle) startAvailabilityPoll() (functionAvailabilityPoll, error) {
	if fb == nil {
		return functionAvailabilityPoll{}, errors.New("jobmgr Function bundle: nil availability poll")
	}
	fb.mu.Lock()
	if fb.retired || !fb.pollable {
		fb.mu.Unlock()
		return functionAvailabilityPoll{}, nil
	}
	if fb.crashed || fb.stuckCallbacks != 0 {
		fb.mu.Unlock()
		return functionAvailabilityPoll{}, jobmgr.ErrProcessAttemptBusy
	}
	callback := &functionCallback{bundle: fb}
	fb.references++
	attempts := fb.attempts
	key := fb.identityKey
	resource := fb.resource
	target := fb.target
	fb.mu.Unlock()
	if attempts == nil {
		callback.complete()
		return functionAvailabilityPoll{}, errors.New("jobmgr Function bundle: availability containment is not bound")
	}
	workerResult := make(chan functionAvailabilityResult, 1)
	attempt, err := attempts.StartProcessAttempt(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: jobmgr.ProcessAttemptIdentity{
			Namespace: jobmgr.ProcessAttemptFunctionPoll,
			Key:       key,
			Resource:  resource,
		},
		Target:    target,
		StopGrace: functionStopGrace,
		OnStuck:   callback.markStuck,
		Work: func(ctx context.Context, _ jobmgr.ProcessAttemptAdmission) error {
			defer callback.complete()
			availability, pollErr := fb.evaluateAvailability()
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			workerResult <- functionAvailabilityResult{
				availability: availability,
				err:          pollErr,
			}
			return nil
		},
	})
	if err != nil {
		callback.complete()
		return functionAvailabilityPoll{}, err
	}
	return functionAvailabilityPoll{
		attempt:      attempt,
		workerResult: workerResult,
	}, nil
}

func (fb *functionBundle) invoke(
	ctx context.Context,
	method string,
	call func(context.Context) (lifecycle.SealedResult, error),
) (lifecycle.SealedResult, error) {
	if fb == nil || ctx == nil || call == nil {
		return functionErrorResult(503, "Function handler is unavailable")
	}
	if context.Cause(ctx) != nil {
		return functionErrorResult(503, "Function handler did not complete before its deadline")
	}
	fb.mu.Lock()
	if fb.retired {
		fb.mu.Unlock()
		return functionErrorResult(503, "Function handler is unavailable")
	}
	if fb.crashed {
		fb.mu.Unlock()
		return fb.crashedResult()
	}
	if fb.stuckCallbacks != 0 {
		fb.mu.Unlock()
		return functionErrorResult(503, "%s is busy: an earlier call did not stop, try again later", fb.subject())
	}
	fb.invocationID++
	invocationID := fb.invocationID
	fb.references++
	attempts := fb.attempts
	key := fb.identityKey
	resource := fb.resource
	target := fb.target
	diagnostics := fb.diagnostics
	callback := &functionCallback{bundle: fb}
	fb.mu.Unlock()

	result := make(chan functionInvocationResult, 1)
	attempt, err := attempts.StartProcessAttempt(ctx, jobmgr.ProcessAttemptPlan{
		Identity: jobmgr.ProcessAttemptIdentity{
			Namespace: jobmgr.ProcessAttemptFunctionInvocation,
			Key:       fmt.Sprintf("%s/invocation/%d", key, invocationID),
			Resource:  resource,
		},
		Target:    target,
		StopGrace: functionStopGrace,
		OnStuck:   callback.markStuck,
		Work: func(attemptCtx context.Context, _ jobmgr.ProcessAttemptAdmission) error {
			defer callback.complete()
			callCtx, cancel := context.WithCancelCause(attemptCtx)
			stop := context.AfterFunc(ctx, func() {
				cancel(context.Cause(ctx))
			})
			sealed, callErr, panicErr := fb.callFunctionInvocation(callCtx, method, call)
			if panicErr != nil {
				jobmgr.ObserveDiagnostic(diagnostics, jobmgr.DiagnosticEvent{
					Level:      jobmgr.DiagnosticError,
					Name:       DiagnosticHandlerPanicked,
					Resource:   resource,
					Generation: target,
					Err:        panicErr,
				})
				sealed, callErr = fb.crashedResult()
			}
			stop()
			cancel(nil)
			result <- functionInvocationResult{
				result: sealed,
				err:    callErr,
			}
			return nil
		},
	})
	if err != nil {
		callback.complete()
		return functionErrorResult(503, "Function handler is unavailable")
	}
	if err := attempt.Await(ctx); err != nil {
		if ctx.Err() != nil || errors.Is(err, jobmgr.ErrProcessAttemptDeadline) {
			return functionErrorResult(503, "Function handler did not complete before its deadline")
		}
		return functionErrorResult(503, "Function handler is unavailable")
	}
	response := <-result
	return response.result, response.err
}

// markStuck blocks the handler and reports whether this callback is the first to do so. It runs under the
// attempt-authority lock. Bundle admissions must therefore release bundle.mu before entering the authority.
func (fc *functionCallback) markStuck() bool {
	bundle := fc.bundle
	bundle.mu.Lock()
	defer bundle.mu.Unlock()
	// The callback can return between the end of its stop grace and this call.
	if fc.completed {
		return false
	}
	fc.stuck = true
	bundle.stuckCallbacks++
	return bundle.stuckCallbacks == 1
}

// markCrashed closes the handler for good. A panicked handler may have corrupted its own state, so it is not entered
// again merely because the callback unwound.
func (fb *functionBundle) markCrashed() {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.crashed = true
}

func (fb *functionBundle) crashedResult() (lifecycle.SealedResult, error) {
	owner := "Netdata"
	if fb.job != nil {
		owner = "the job"
	}
	return functionErrorResult(503, "%s is unavailable: a request crashed, restart %s", fb.subject(), owner)
}

// subject names the handler in error messages.
func (fb *functionBundle) subject() string {
	if fb.job != nil {
		return fmt.Sprintf("Function handler of job %q", fb.job.Name())
	}
	return fmt.Sprintf("Function handler of %q", fb.module)
}

func (fc *functionCallback) complete() {
	if fc == nil || fc.bundle == nil {
		return
	}
	bundle := fc.bundle
	bundle.mu.Lock()
	if fc.completed {
		bundle.mu.Unlock()
		return
	}
	fc.completed = true
	if fc.stuck {
		bundle.stuckCallbacks--
	}
	if bundle.references <= 0 {
		bundle.mu.Unlock()
		panic("jobmgr Function bundle: callback reference underflow")
	}
	bundle.references--
	start := bundle.startCleanupLocked()
	bundle.mu.Unlock()
	if start {
		go bundle.cleanup()
	}
}

func (fb *functionBundle) callFunctionInvocation(
	ctx context.Context,
	method string,
	call func(context.Context) (lifecycle.SealedResult, error),
) (result lifecycle.SealedResult, err error, panicErr error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			fb.markCrashed()
			result = lifecycle.SealedResult{}
			err = nil
			panicErr = functionPanic(method, recovered)
		}
	}()
	result, err = call(ctx)
	return result, err, nil
}

func newAgentFunctionBundle(
	module string,
	creator collectorapi.Creator,
	methods []funcapi.FunctionConfig,
) (*functionBundle, error) {
	return newFunctionBundle(functionBundleAgent, module, collectorHandlerFactory(creator, nil), nil, methods)
}

func newJobFunctionBundle(
	module string,
	creator collectorapi.Creator,
	job collectorapi.RuntimeJob,
	methods []funcapi.FunctionConfig,
) (*functionBundle, error) {
	return newFunctionBundle(functionBundleJob, module, collectorHandlerFactory(creator, job), job, methods)
}

func collectorHandlerFactory(creator collectorapi.Creator, job collectorapi.RuntimeJob) func() funcapi.MethodHandler {
	if creator.MethodHandler == nil {
		return nil
	}
	return func() funcapi.MethodHandler { return creator.MethodHandler(job) }
}

func newFunctionBundle(
	kind functionBundleKind,
	module string,
	create func() funcapi.MethodHandler,
	job collectorapi.RuntimeJob,
	methods []funcapi.FunctionConfig,
) (*functionBundle, error) {
	if module == "" ||
		(kind != functionBundleAgent && kind != functionBundleJob) ||
		kind == functionBundleAgent && job != nil ||
		kind == functionBundleJob && (job == nil || job.ModuleName() != module) {
		return nil, errors.New("jobmgr Function bundle: invalid construction")
	}
	if len(methods) != 0 && create == nil {
		return nil, errors.New("jobmgr Function bundle: no method handler factory")
	}
	var handler funcapi.MethodHandler
	if len(methods) != 0 {
		var err error
		handler, err = callHandlerFactory(create)
		if err != nil {
			return nil, err
		}
		if nilMethodHandler(handler) {
			return nil, errors.New("jobmgr Function bundle: handler factory returned a nil method handler")
		}
	}
	bundle := &functionBundle{
		kind:        kind,
		module:      module,
		job:         job,
		handler:     handler,
		methods:     append([]funcapi.FunctionConfig(nil), methods...),
		references:  1,
		cleanupDone: make(chan struct{}),
	}
	if kind == functionBundleAgent {
		for _, method := range methods {
			bundle.pollable = bundle.pollable || method.Available != nil
		}
	} else if callback, ok := job.Collector().(collectorapi.FunctionAvailability); ok && callback != nil {
		// Job staging precedes runtime startup. Only a running-job poll can
		// establish readiness for methods gated by the collector.
		bundle.pollable = len(methods) != 0
		return bundle, nil
	}
	initial, err := bundle.evaluateAvailability()
	if err != nil {
		bundle.retire()
		return nil, joinRetainedBundleCleanup(
			err,
			bundle.wait(context.Background()),
		)
	}
	bundle.availability = initial
	return bundle, nil
}

func callHandlerFactory(
	create func() funcapi.MethodHandler,
) (handler funcapi.MethodHandler, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			handler = nil
			err = lifecycle.RetainOwnership(fmt.Errorf(
				"%w in Function MethodHandler: %v",
				lifecycle.ErrTaskPanic,
				recovered,
			))
		}
	}()
	return create(), nil
}

func nilMethodHandler(handler funcapi.MethodHandler) bool {
	if handler == nil {
		return true
	}
	reflected := reflect.ValueOf(handler)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func joinRetainedBundleCleanup(err, cleanupErr error) error {
	err = errors.Join(err, cleanupErr)
	if cleanupErr != nil {
		err = lifecycle.RetainOwnership(err)
	}
	return err
}

func callInstanceFunctions(
	creator collectorapi.Creator,
	job collectorapi.RuntimeJob,
) (methods []funcapi.FunctionConfig, err error) {
	if creator.InstanceFunctions == nil {
		return nil, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			methods = nil
			err = lifecycle.RetainOwnership(fmt.Errorf(
				"%w in Function InstanceFunctions: %v",
				lifecycle.ErrTaskPanic,
				recovered,
			))
		}
	}()
	return creator.InstanceFunctions(job), nil
}

func callModuleFunctions(
	name string,
	callback func() []funcapi.FunctionConfig,
) (methods []funcapi.FunctionConfig, err error) {
	if callback == nil {
		return nil, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			methods = nil
			err = lifecycle.RetainOwnership(fmt.Errorf(
				"%w in Function %s: %v",
				lifecycle.ErrTaskPanic,
				name,
				recovered,
			))
		}
	}()
	return callback(), nil
}

func callFunctionAvailability(callback func() bool) (available bool, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w in Function availability: %v", lifecycle.ErrTaskPanic, recovered)
		}
	}()
	return callback(), nil
}

func (fb *functionBundle) acquire() error {
	if fb == nil {
		return errors.New("jobmgr Function bundle: nil acquire")
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if fb.retired || fb.references <= 0 {
		return errors.New("jobmgr Function bundle: acquire after retirement")
	}
	fb.references++
	return nil
}

func (fb *functionBundle) release() {
	if fb == nil {
		return
	}
	fb.mu.Lock()
	if fb.references <= 0 {
		fb.mu.Unlock()
		panic("jobmgr Function bundle: reference underflow")
	}
	fb.references--
	start := fb.startCleanupLocked()
	fb.mu.Unlock()
	if start {
		go fb.cleanup()
	}
}

func (fb *functionBundle) retire() {
	if fb == nil {
		return
	}
	fb.mu.Lock()
	if fb.retired {
		fb.mu.Unlock()
		return
	}
	fb.retired = true
	fb.references--
	start := fb.startCleanupLocked()
	fb.mu.Unlock()
	if start {
		go fb.cleanup()
	}
}

func (fb *functionBundle) startCleanupLocked() bool {
	if !fb.retired || fb.references != 0 || fb.cleanupStart {
		return false
	}
	fb.cleanupStart = true
	return true
}

func (fb *functionBundle) cleanup() {
	if fb.handler != nil {
		// Caller waits stay cancelable; the enclosing module/job attempt owns
		// physical cleanup until this callback returns or the process exits.
		fb.cleanupErr = callMethodCleanup(context.Background(), fb.handler)
	}
	close(fb.cleanupDone)
}

func (fb *functionBundle) wait(ctx context.Context) error {
	if fb == nil {
		return nil
	}
	select {
	case <-fb.cleanupDone:
		fb.mu.Lock()
		defer fb.mu.Unlock()
		return fb.cleanupErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (fb *functionBundle) evaluateAvailability() (map[string]bool, error) {
	if fb == nil {
		return nil, errors.New("jobmgr Function bundle: nil availability refresh")
	}
	next := make(map[string]bool, len(fb.methods))
	if fb.pollable && fb.job != nil && !fb.job.IsRunning() {
		return next, nil
	}
	for _, method := range fb.methods {
		available := true
		var err error
		switch fb.kind {
		case functionBundleAgent:
			if method.Available != nil {
				available, err = callFunctionAvailability(method.Available)
			}
		case functionBundleJob:
			if callback, ok := fb.job.Collector().(collectorapi.FunctionAvailability); ok && callback != nil {
				available, err = callFunctionAvailability(func() bool {
					return callback.FunctionAvailable(method.ID)
				})
			}
		default:
			err = errors.New("jobmgr Function bundle: invalid availability kind")
		}
		if err != nil {
			return nil, err
		}
		next[method.ID] = available
	}
	return next, nil
}

func (fb *functionBundle) commitAvailability(next map[string]bool) bool {
	// Runtime exit takes effect before the failure command detaches the job.
	if fb.job != nil && !fb.job.IsRunning() {
		next = nil
	} else if next == nil {
		return false // failed or canceled observation of a live owner
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if fb.retired || maps.Equal(fb.availability, next) {
		return false
	}
	fb.availability = next
	return true
}

// available reports whether the method is ready to serve requests. A job can exit between its last poll and a
// membership reconciliation. A stuck or crashed handler stays available: invoke rejects its requests with the reason.
func (fb *functionBundle) available(method string) bool {
	if fb == nil || fb.job != nil && !fb.job.IsRunning() {
		return false
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return !fb.retired && fb.availability[method]
}
