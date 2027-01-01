// SPDX-License-Identifier: GPL-3.0-or-later

package jobruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartemit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/hostoutput"
	"github.com/netdata/netdata/go/plugins/plugin/framework/internal/chartbatch"
	"github.com/netdata/netdata/go/plugins/plugin/framework/runtimecomp"
	"github.com/netdata/netdata/go/plugins/plugin/framework/tickstate"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
)

type JobV2Config struct {
	PluginName              string
	Name                    string
	ModuleName              string
	FullName                string
	Source                  string
	Module                  collectorapi.CollectorV2
	Labels                  map[string]string
	Out                     io.Writer
	CleanupOut              io.Writer // terminal cleanup sink; defaults to Out
	UpdateEvery             int
	CollectionOffset        time.Duration
	AutoDetectEvery         int
	IsStock                 bool
	Vnode                   vnodes.VirtualNode
	VnodeName               string
	VnodeRevision           uint64
	VnodeMetadataRevision   uint64
	VnodeLookup             VnodeLookup
	Publication             *hostoutput.Publisher
	FunctionOnly            bool
	StoreFirst              bool
	UseTickTime             bool // stamp completed intervals at the whole second of the tick
	RuntimeService          runtimecomp.Service
	LifecycleErrorSanitizer func(error) error
}

func NewJobV2(cfg JobV2Config) *JobV2 {
	var buf bytes.Buffer
	if cfg.UpdateEvery <= 0 {
		cfg.UpdateEvery = 1
	}
	publisher := cfg.Publication
	if publisher == nil {
		publisher = hostoutput.New()
	}

	j := &JobV2{
		pluginName:              cfg.PluginName,
		name:                    cfg.Name,
		moduleName:              cfg.ModuleName,
		fullName:                cfg.FullName,
		updateEvery:             cfg.UpdateEvery,
		autoDetectEvery:         cfg.AutoDetectEvery,
		autoDetectTries:         infTries,
		isStock:                 cfg.IsStock,
		functionOnly:            cfg.FunctionOnly,
		storeFirst:              cfg.StoreFirst,
		useTickTime:             cfg.UseTickTime,
		module:                  cfg.Module,
		labels:                  cloneLabels(cfg.Labels),
		out:                     cfg.Out,
		stopCtrl:                newStopController(),
		ticks:                   newCollectionTicks(cfg.CollectionOffset),
		buf:                     &buf,
		api:                     netdataapi.New(&buf),
		vnode:                   cfg.Vnode,
		vnodeName:               cfg.VnodeName,
		vnodeRevision:           cfg.VnodeRevision,
		vnodeMetadataRevision:   cfg.VnodeMetadataRevision,
		vnodeLookup:             cfg.VnodeLookup,
		publication:             publisher,
		runtimeService:          cfg.RuntimeService,
		lifecycleErrorSanitizer: cfg.LifecycleErrorSanitizer,
	}
	if j.out == nil {
		j.out = io.Discard
	}
	j.cleanupOut = cfg.CleanupOut
	if j.cleanupOut == nil {
		j.cleanupOut = j.out
	}
	j.selfMetrics = newJobSelfMetrics(j.pluginName, j.moduleName, j.name, j.fullName, j.updateEvery, j.labels)

	log := logger.New().With(jobLoggerAttrs(j.ModuleName(), j.Name(), cfg.Source)...)
	j.Logger = log
	if j.module != nil {
		moduleLog := log
		if sanitize := LifecycleLogMessageSanitizer(cfg.LifecycleErrorSanitizer); sanitize != nil {
			moduleLog = moduleLog.WithMessageSanitizer(sanitize)
		}
		j.module.GetBase().Logger = moduleLog
		supplyConfiguredVnode(j.module, &j.vnode)
	}
	return j
}

type JobV2 struct {
	pluginName      string
	name            string
	moduleName      string
	fullName        string
	updateEvery     int
	autoDetectEvery int
	autoDetectTries int
	isStock         bool
	functionOnly    bool
	storeFirst      bool
	useTickTime     bool
	labels          map[string]string

	*logger.Logger

	module                  collectorapi.CollectorV2
	lifecycleErrorSanitizer func(error) error

	managed atomic.Pointer[ManagedRun]

	initialized bool
	panicked    atomic.Bool

	store metrix.CollectorStore
	cycle metrix.CycleController

	scopeStates       map[string]*jobV2ScopeState
	chartTemplates    *collectorapi.ChartTemplateSource
	engineOptions     []chartengine.Option
	runtimeStore      metrix.RuntimeStore
	runtimeAggregator *chartengine.RuntimeAggregator

	retries     atomic.Int64
	selfMetrics jobSelfMetrics

	vnodeMu               sync.RWMutex
	vnode                 vnodes.VirtualNode
	vnodeName             string
	vnodeRevision         uint64
	vnodeMetadataRevision uint64
	vnodeLookup           VnodeLookup

	publication *hostoutput.Publisher

	ctxMu     sync.RWMutex
	runCtx    context.Context
	cancelRun context.CancelFunc

	ticks      collectionTicks
	out        io.Writer
	cleanupOut io.Writer
	buf        *bytes.Buffer
	api        *netdataapi.API

	// outputs is the block the scope outputs of one cycle share. Writers only
	// borrow a payload for the commit call, so the next cycle reuses the block.
	outputs []byte

	stopCtrl stopController

	runtimeService             runtimecomp.Service
	runtimeComponentName       string
	runtimeComponentRegistered bool

	skipTracker tickstate.SkipTracker
}

type jobV2PreparedEmission struct {
	scopes       []jobV2PreparedScopeEmission
	scopeFailure bool
}

type jobV2PreparedScopeEmission struct {
	scope    *jobV2ScopeState
	attempt  chartengine.EmissionAttempt
	decision jobV2EmissionDecision
	output   []byte
	live     bool
}

func (prepared *jobV2PreparedScopeEmission) Commit() error {
	return prepared.attempt.Commit()
}

func (prepared *jobV2PreparedScopeEmission) Abort() error {
	if prepared.decision.owner != nil && prepared.decision.owner != prepared.scope.host.owner {
		prepared.decision.owner.Release()
	}
	prepared.attempt.Abort()
	return nil
}

type jobV2ScopeState struct {
	scopeKey string
	scope    metrix.HostScope
	engine   *chartengine.Engine
	updates  chartbatch.Buffer[chartengine.UpdateChartAction, chartengine.ActionKind]
	host     jobV2HostState
}

func (j *JobV2) FullName() string   { return j.fullName }
func (j *JobV2) ModuleName() string { return j.moduleName }
func (j *JobV2) Name() string       { return j.name }
func (j *JobV2) IsRunning() bool {
	run := j.managed.Load()
	return run != nil && run.Running()
}
func (j *JobV2) Collector() any { return j.module }
func (j *JobV2) AutoDetectionEvery() int {
	return j.autoDetectEvery
}
func (j *JobV2) RetryAutoDetection() bool {
	return retryAutoDetection(j.autoDetectEvery, j.autoDetectTries)
}
func (j *JobV2) refreshVnodeSnapshot() {
	if j.vnodeName == "" || j.vnodeLookup == nil {
		return
	}
	snapshot, ok := j.vnodeLookup(j.vnodeName)
	if !ok {
		return
	}
	j.applyVnodeSnapshot(snapshot)
}

func (j *JobV2) applyVnodeSnapshot(snapshot VnodeSnapshot) {
	if snapshot.Vnode == nil {
		return
	}

	if snapshot.Revision != 0 {
		j.vnodeMu.Lock()
		stale := snapshot.Revision <= j.vnodeRevision
		j.vnodeMu.Unlock()
		if stale {
			return
		}
	}
	next := snapshot.Vnode.Copy()

	j.vnodeMu.Lock()
	if snapshot.Revision != 0 && snapshot.Revision <= j.vnodeRevision {
		j.vnodeMu.Unlock()
		return
	}
	j.vnode = *next
	if snapshot.Revision != 0 {
		j.vnodeRevision = snapshot.Revision
	}
	if snapshot.MetadataRevision != 0 {
		j.vnodeMetadataRevision = snapshot.MetadataRevision
	}
	j.vnodeMu.Unlock()
	supplyConfiguredVnode(j.module, &j.vnode)
}

func (j *JobV2) Cleanup() {
	j.cleanup(true)
}

// CleanupRejected releases a constructed job without emitting cleanup output.
func (j *JobV2) CleanupRejected() {
	j.cleanup(false)
}

func (j *JobV2) cleanup(emit bool) {
	j.outputs = nil
	defer func() { j.releaseAllScopeOwners(); j.clearAllScopeStateAfterCleanup() }()
	defer j.selfMetrics.clear()
	j.buf.Reset()
	snapshots := j.captureScopeCleanupSnapshots()
	j.unregisterRuntimeComponent()
	if j.module != nil {
		j.module.Cleanup(context.Background())
	}
	if !emit || !collectorapi.ShouldObsoleteCharts() {
		return
	}

	for _, snapshot := range snapshots {
		if len(snapshot.charts) == 0 {
			continue
		}

		env := j.emitEnv(jobV2EmissionDecision{})
		if snapshot.host.isVnode() {
			env.HostScope = &chartemit.HostScope{
				GUID: snapshot.host.guid,
			}
		}
		j.buf.Reset()
		if err := chartemit.ApplyPlan(j.api, snapshot.charts.ObsoletePlan(), env); err != nil {
			j.Warningf("cleanup apply plan failed for host scope %q: %v", snapshot.scopeKey, err)
			j.buf.Reset()
			continue
		}
		if _, err := commitHostOutput(j.cleanupOut, hostoutput.Request{
			Owner:      snapshot.owner,
			Definition: snapshot.definition,
			Payload:    j.buf.Bytes(),
			Cleanup:    true,
		}, nil); err != nil {
			j.Warningf("cleanup output failed for host scope %q: %v", snapshot.scopeKey, err)
		}
		j.buf.Reset()
	}
	j.selfMetrics.cleanup(j.api)
	if j.buf.Len() > 0 {
		if _, err := commitHostOutput(j.cleanupOut, hostoutput.Request{
			Payload: j.buf.Bytes(),
			Cleanup: true,
		}, nil); err != nil {
			j.Warningf("self-metrics cleanup output failed: %v", err)
		}
		j.buf.Reset()
	}
}

// AutoDetectionManaged leaves failure cleanup with the Job Manager factory.
func (j *JobV2) AutoDetectionManaged(ctx context.Context) (err error) {
	return j.autoDetection(ctx)
}

func (j *JobV2) autoDetection(ctx context.Context) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = sanitizeLifecycleError(j.lifecycleErrorSanitizer, fmt.Errorf("panic %v", r))
			j.panicked.Store(true)
			j.disableAutoDetection()
			j.Errorf("PANIC %v", err)
			if logger.Level.Enabled(slog.LevelDebug) {
				j.Errorf("STACK: %s", debug.Stack())
			}
		}
	}()
	if j.isStock {
		j.Mute()
	}

	if rawErr := j.init(ctx); rawErr != nil {
		if !keepsInitRetry(rawErr) {
			j.disableAutoDetection()
		}
		err = sanitizeLifecycleError(j.lifecycleErrorSanitizer, rawErr)
		logDetectionFailure(ctx, j.Logger, "init", err)
		j.Unmute()
		return err
	}
	if rawErr := j.check(ctx); rawErr != nil {
		err = sanitizeLifecycleError(j.lifecycleErrorSanitizer, rawErr)
		logDetectionFailure(ctx, j.Logger, "check", err)
		j.Unmute()
		return err
	}
	j.Unmute()
	j.Info("check success")
	if rawErr := j.postCheck(); rawErr != nil {
		err = sanitizeLifecycleError(j.lifecycleErrorSanitizer, rawErr)
		j.Errorf("postCheck failed: %v", err)
		j.disableAutoDetection()
		return err
	}
	return nil
}

// StartManaged owns the loop and joins Run before returning. Cleanup remains
// with the process owner. Run failures settle independently of a blocked Collect.
func (j *JobV2) StartManaged(run *ManagedRun) {
	j.stopCtrl.markStarted()
	j.managed.Store(run)
	runCtx := run.Context()
	j.setRunContext(runCtx, func() { run.Stop(nil) })
	defer func() {
		run.Stop(nil)
		j.setRunContext(nil, nil)
		j.stopCtrl.markStopped()
		j.Info("stopped")
	}()
	if j.stopCtrl.stopRequested() {
		run.Stop(nil)
		return
	}
	var runnerDone chan struct{}
	if runner, ok := j.module.(collectorapi.CollectorV2Runner); ok {
		runnerDone = make(chan struct{})
		go func() {
			defer close(runnerDone)
			j.runCollectorRunner(j.moduleContextFrom(runCtx), runner, run)
		}()
		defer func() { run.Stop(nil); <-runnerDone }()
	} else {
		run.Ready()
	}
	select {
	case <-run.StartupDone():
	case <-runCtx.Done():
		run.Stop(context.Cause(runCtx))
	case <-j.stopCtrl.stopCh:
		run.Stop(nil)
	}
	if !run.Running() {
		return
	}
	if j.functionOnly {
		j.Info("started in function-only mode")
	} else {
		j.Infof("started (v2), data collection interval %ds", j.updateEvery)
	}
	var delay collectionDelay
	var lastRunStopped time.Time
	defer delay.stop()
	for {
		tick, ok := j.ticks.wait(runCtx, j.stopCtrl.stopCh)
		if !ok {
			return
		}
		if j.functionOnly || !run.Running() {
			continue
		}
		if j.ticks.hasOffset() && j.ticks.skipOverlapping(tick, lastRunStopped, j.updateEvery, &j.skipTracker, j.Logger) {
			continue
		}
		if !j.shouldCollect(tick.clock) {
			continue
		}
		if j.ticks.hasOffset() {
			if !delay.wait(runCtx, j.stopCtrl.stopCh, tick.at) {
				return
			}
			if !run.Running() {
				continue
			}
		}
		markRunStartWithResumeLog(&j.skipTracker, j.Logger)
		// tick.at is the deadline of this run. Its sample belongs to the second of the broadcast.
		j.runOnceAt(tick.at.Add(-j.ticks.delay))
		lastRunStopped = time.Now()
		j.skipTracker.MarkRunStop(lastRunStopped)
	}
}

func (j *JobV2) runCollectorRunner(ctx context.Context, runner collectorapi.CollectorV2Runner, run *ManagedRun) (err error) {
	defer func() {
		var stack []byte
		if recovered := recover(); recovered != nil {
			err = newRunFailure(fmt.Errorf("panic %v", recovered), "panic", j.lifecycleErrorSanitizer)
			if logger.Level.Enabled(slog.LevelDebug) {
				stack = debug.Stack()
			}
		}
		// Revoke output before logging, which can itself block on I/O.
		run.Complete(err)
		if failure := run.Failure(); err == nil && failure != nil {
			err = failure
		}
		if err != nil {
			j.Errorf("collector runner failed: %v", err)
		}
		if len(stack) != 0 {
			j.Errorf("STACK: %s", stack)
		}
	}()
	err = runner.Run(ctx, run.Ready)
	if err == nil || (ctx.Err() != nil && cancellationOnly(err, ctx.Err(), context.Cause(ctx))) {
		return nil
	}
	return newRunFailure(err, "error", j.lifecycleErrorSanitizer)
}

func (j *JobV2) Stop() {
	j.cancelRunContext()
	j.stopCtrl.stopAndWait()
}

func (j *JobV2) Tick(clock int) {
	j.TickAt(clock, time.Now())
}

func (j *JobV2) TickAt(clock int, at time.Time) {
	j.ticks.send(
		collectionTick{
			clock: clock,
			at:    at,
		},
		j.functionOnly,
		j.updateEvery,
		int(j.retries.Load()),
		&j.skipTracker,
		j.Logger,
	)
}

func (j *JobV2) shouldCollect(clock int) bool {
	return j.ticks.due(clock, j.updateEvery, int(j.retries.Load()))
}

func (j *JobV2) init(ctx context.Context) error {
	if j.initialized {
		return nil
	}
	if err := j.module.Init(j.moduleContextFrom(ctx)); err != nil {
		return err
	}
	j.initialized = true
	return nil
}

func (j *JobV2) check(ctx context.Context) error {
	if err := j.module.Check(j.moduleContextFrom(ctx)); err != nil {
		consumeAutoDetectTry(&j.autoDetectTries)
		return err
	}
	return nil
}

func (j *JobV2) postCheck() error {
	if j.functionOnly {
		// Match v1 semantics: function-only jobs validate connectivity only.
		return nil
	}

	store := j.module.MetricStore()
	if store == nil {
		return fmt.Errorf("nil metric store")
	}
	managed, ok := metrix.AsCycleManagedStore(store)
	if !ok {
		return fmt.Errorf("metric store is not cycle-managed")
	}
	if _, ok := store.Read(metrix.ReadFlatten()).(metrix.FreshVisibleHostScopesReader); !ok {
		return fmt.Errorf("metric store reader does not expose fresh-visible host scopes")
	}

	opts := []chartengine.Option{
		chartengine.WithLogger(j.Logger.With(slog.String("component", "chartengine"))),
		chartengine.WithEmitTypeIDBudgetPrefix(j.fullName),
	}
	templates, err := collectorapi.NewChartTemplateSource(j.module, opts...)
	if err != nil {
		return err
	}
	if _, err := templates.Capture(); err != nil {
		return err
	}

	j.store = store
	j.cycle = managed.CycleController()
	j.scopeStates = make(map[string]*jobV2ScopeState)
	j.chartTemplates = templates
	j.engineOptions = opts
	j.runtimeStore = metrix.NewRuntimeStore()
	j.runtimeAggregator = chartengine.NewRuntimeAggregator(j.runtimeStore)
	if err := j.registerRuntimeComponent(); err != nil {
		j.Warningf("runtime metrics registration failed: %v", err)
	}
	return nil
}

func (j *JobV2) runOnceAt(tick time.Time) {
	defer j.ResetAllOnce()
	defer j.flushRuntimeAggregator()

	j.refreshVnodeSnapshot()

	curTime := time.Now()
	start := netdataapi.NewSampleTime(curTime)
	sample := start
	if j.useTickTime {
		// The Agent scheduler wakes on second boundaries. Drop wake-up jitter
		// so adjacent completed intervals occupy distinct storage slots.
		sample = netdataapi.NewSampleTime(tick.Truncate(time.Second))
	}
	prepared, ok := j.collectAndEmit(sample)
	elapsed := int64(durationTo(time.Since(curTime), time.Millisecond))
	if ok && !j.panicked.Load() {
		if err := j.finishPreparedEmission(prepared); err != nil {
			if outputDropped(err) {
				j.Debugf("collection output dropped: %v", err)
			} else {
				j.Warningf("finalize emission failed: %v", err)
			}
			ok = false
		}
	}
	if ok {
		j.retries.Store(0)
	} else {
		j.retries.Add(1)
	}
	j.buf.Reset()
	if !j.panicked.Load() {
		self := j.selfMetrics.prepare(j.api, start, elapsed, ok, false)
		if _, err := commitHostOutput(j.out, hostoutput.Request{
			Payload: j.buf.Bytes(),
		}, self); err != nil && !outputDropped(err) {
			j.Warningf("self-metrics output failed: %v", err)
		}
		j.buf.Reset()
	}
}

func (j *JobV2) flushRuntimeAggregator() {
	if j != nil && j.runtimeAggregator != nil {
		j.runtimeAggregator.Flush()
	}
}

// collectAndEmit runs one collection and prepares each host scope's output, with
// every chart sample timed at the run's start (sample).
func (j *JobV2) collectAndEmit(sample netdataapi.SampleTime) (prepared jobV2PreparedEmission, ok bool) {
	j.panicked.Store(false)
	cycleOpen := false

	defer func() {
		if r := recover(); r != nil {
			j.buf.Reset()
			if j.runtimeAggregator != nil {
				j.runtimeAggregator.Reset()
			}
			if cycleOpen {
				// Recover path must close staged frame to keep subsequent cycles valid.
				func() {
					defer func() { _ = recover() }()
					j.cycle.AbortCycle()
				}()
			}
			j.abortPreparedEmission(prepared)
			j.panicked.Store(true)
			err := sanitizeLifecycleError(j.lifecycleErrorSanitizer, fmt.Errorf("panic %v", r))
			j.Errorf("PANIC: %v", err)
			if logger.Level.Enabled(slog.LevelDebug) {
				j.Errorf("STACK: %s", debug.Stack())
			}
		}
	}()

	j.cycle.BeginCycle()
	cycleOpen = true
	ctx := j.moduleContext()
	if err := j.module.Collect(ctx); err != nil {
		j.cycle.AbortCycle()
		cycleOpen = false
		err = sanitizeLifecycleError(j.lifecycleErrorSanitizer, err)
		if ctx.Err() != nil {
			j.Infof("collect canceled: %v", err)
		} else {
			j.Warningf("collect failed: %v", err)
		}
		return jobV2PreparedEmission{}, false
	}
	candidate, err := j.chartTemplates.Capture()
	if err != nil {
		j.cycle.AbortCycle()
		cycleOpen = false
		j.Warningf("chart template capture failed: %v", sanitizeLifecycleError(j.lifecycleErrorSanitizer, err))
		return jobV2PreparedEmission{}, false
	}
	if err := j.cycle.CommitCycleSuccess(); err != nil {
		cycleOpen = false
		j.Warningf("commit cycle failed: %v", err)
		return jobV2PreparedEmission{}, false
	}
	cycleOpen = false

	work := j.scopeWork()
	prepared.scopes = make([]jobV2PreparedScopeEmission, 0, len(work))
	// Scope outputs share one block per cycle; each scope's output is capped at its own end.
	// Truncating on take keeps bytes of an earlier cycle, failed or panicked, out of this one.
	outputs := j.outputs[:0]
	for _, item := range work {
		scopePrepared, scopeOK := j.prepareScopeEmission(item.scope, item.live, sample, candidate, &outputs)
		if !scopeOK {
			prepared.scopeFailure = true
			continue
		}
		prepared.scopes = append(prepared.scopes, scopePrepared)
	}
	j.outputs = recycleOutputBlock(outputs)
	j.Debugf("v2 scope count: %d", len(j.scopeStates))
	if len(prepared.scopes) == 0 && prepared.scopeFailure {
		return prepared, false
	}
	return prepared, true
}

const (
	// A reused output block keeps the capacity its largest cycle grew, so it is
	// replaced once a cycle fills less than 1/outputBlockShrinkRatio of it: retained
	// capacity stays within 4x of the current cycle's output.
	outputBlockShrinkRatio = 4
	// outputBlockShrinkMinCap exempts small blocks, which are cheaper to keep than to
	// replace.
	outputBlockShrinkMinCap = 64 << 10
)

// recycleOutputBlock returns the block the next cycle reuses. A block sized by a past
// burst is replaced by one that fits the cycle that just ran.
func recycleOutputBlock(block []byte) []byte {
	if cap(block) >= outputBlockShrinkMinCap && len(block)*outputBlockShrinkRatio < cap(block) {
		return make([]byte, 0, len(block))
	}
	return block
}

func (j *JobV2) finishPreparedEmission(prepared jobV2PreparedEmission) error {
	successes := 0
	failures := 0
	var finalErr error
	for index := range prepared.scopes {
		scope := &prepared.scopes[index]
		publication, err := commitHostOutput(
			j.out,
			hostoutput.Request{
				Owner:      scope.decision.owner,
				Definition: scope.decision.definition,
				Payload:    scope.output,
			},
			scope,
		)
		if err != nil {
			failures++
			finalErr = errors.Join(finalErr, err)
			if !outputDropped(err) {
				j.Warningf("finalize emission for host scope %q failed: %v", scope.scope.scopeKey, err)
			}
			continue
		}
		if publication.Conflict != nil {
			j.Warningf("conflicting vnode metadata for guid %q", scope.decision.targetHost.guid)
		}
		j.commitScopeEmission(scope)
		successes++
	}
	if prepared.scopeFailure {
		failures++
	}
	if successes == 0 && failures > 0 {
		if finalErr != nil {
			return finalErr
		}
		return fmt.Errorf("all host scope emissions failed")
	}
	return nil
}

func (j *JobV2) prepareScopeEmission(
	scope metrix.HostScope,
	live bool,
	sample netdataapi.SampleTime,
	candidate *chartengine.TemplateSet,
	outputs *[]byte,
) (prepared jobV2PreparedScopeEmission, ok bool) {
	var attempt chartengine.EmissionAttempt
	var decision jobV2EmissionDecision
	var state *jobV2ScopeState
	var err error
	defer func() {
		if !ok {
			if decision.owner != nil && (state == nil || decision.owner != state.host.owner) {
				decision.owner.Release()
			}
			attempt.Abort()
			j.buf.Reset()
		}
	}()

	state, err = j.ensureScopeState(scope)
	if err != nil {
		j.Warningf("prepare host scope %q failed: %v", scope.ScopeKey, err)
		return jobV2PreparedScopeEmission{}, false
	}

	if state.scopeKey == defaultHostScopeKey {
		vnode := j.currentVnode()
		decision, err = state.host.prepareEmission(vnode)
		if err != nil {
			j.Warningf("prepare default host scope failed: %v", err)
			return jobV2PreparedScopeEmission{}, false
		}
	} else {
		decision, err = state.host.prepareScopedEmission(state.scope)
		if err != nil {
			j.Warningf("prepare host scope %q failed: %v", state.scopeKey, err)
			return jobV2PreparedScopeEmission{}, false
		}
	}

	stage := "build plan"
	attempt, err = state.engine.PrepareEmission(
		j.store.Read(metrix.ReadRaw(), metrix.ReadFlatten(), metrix.ReadHostScope(state.scopeKey)),
		chartengine.PlanOptions{TemplateSet: candidate, ResetMaterialized: decision.needEngineReload},
		&state.updates,
		func(actions []chartengine.EngineAction) error {
			stage = "prepare vnode emission"
			if err := j.prepareScopeVnodeEmission(state, &decision, len(actions) > 0); err != nil {
				return err
			}
			j.buf.Reset()
			env := j.emitEnv(decision)
			env.CollectedAt = sample
			stage = "apply plan"
			return chartemit.ApplyPlan(j.api, chartengine.Plan{Actions: actions}, env)
		},
	)
	if err != nil {
		j.Warningf("%s for host scope %q failed: %v", stage, state.scopeKey, err)
		return jobV2PreparedScopeEmission{}, false
	}
	start := len(*outputs)
	*outputs = append(*outputs, j.buf.Bytes()...)
	output := (*outputs)[start:len(*outputs):len(*outputs)]
	j.buf.Reset()

	prepared = jobV2PreparedScopeEmission{
		scope:    state,
		attempt:  attempt,
		decision: decision,
		output:   output,
		live:     live,
	}
	return prepared, true
}

func (j *JobV2) commitScopeEmission(prepared *jobV2PreparedScopeEmission) {
	if prepared.scope == nil {
		return
	}
	state := prepared.scope
	decision := prepared.decision

	state.host.commitSuccessfulEmission(prepared.attempt, decision)
	if !prepared.live && len(state.host.cleanupCharts) == 0 {
		state.host.owner.Release()
		delete(j.scopeStates, state.scopeKey)
	}
}

func (j *JobV2) abortPreparedEmission(prepared jobV2PreparedEmission) {
	for _, scope := range prepared.scopes {
		scope.Abort()
	}
}

func (j *JobV2) emitEnv(decision jobV2EmissionDecision) chartemit.EmitEnv {
	env := chartemit.EmitEnv{
		TypeID:      j.fullName,
		UpdateEvery: j.updateEvery,
		Plugin:      j.pluginName,
		Module:      j.moduleName,
		JobName:     j.name,
		JobLabels:   j.labels,
		StoreFirst:  j.storeFirst,
	}
	env.HostScope = decision.hostScope
	return env
}

func (j *JobV2) currentVnode() vnodes.VirtualNode {
	if j.module != nil && j.vnodeName == "" {
		if vnode := j.module.VirtualNode(); vnode != nil {
			return *vnode.Copy()
		}
	}
	j.vnodeMu.RLock()
	defer j.vnodeMu.RUnlock()
	return *j.vnode.Copy()
}

func (j *JobV2) prepareScopeVnodeEmission(
	state *jobV2ScopeState,
	decision *jobV2EmissionDecision,
	hasActions bool,
) error {
	if decision == nil || !decision.targetHost.isVnode() || !hasActions {
		return nil
	}
	if state == nil {
		return fmt.Errorf("nil host scope state")
	}
	if state.scopeKey == defaultHostScopeKey {
		vnode := j.currentVnode()
		labels := vnode.Labels
		if vnode.StaleAfter != nil {
			labels = vnode.HostLabels()
		}
		return j.prepareVnodeEmission(state, decision, netdataapi.HostInfo{
			GUID:     vnode.GUID,
			Hostname: vnode.Hostname,
			Labels:   labels,
		})
	}
	return j.prepareVnodeEmission(state, decision, metrixHostScopeInfo(state.scope))
}

func (j *JobV2) prepareVnodeEmission(
	state *jobV2ScopeState,
	decision *jobV2EmissionDecision,
	info netdataapi.HostInfo,
) error {
	owner := state.host.owner
	if owner == nil || state.host.ownerGUID != info.GUID {
		owner = j.publication.NewOwner(info.GUID)
	}
	definition, err := owner.Prepare(info)
	if err != nil {
		if owner != state.host.owner {
			owner.Release()
		}
		return err
	}
	decision.owner = owner
	decision.definition = definition
	return nil
}

func (j *JobV2) disableAutoDetection() {
	disableAutoDetection(&j.autoDetectEvery)
}

func cloneLabels(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	maps.Copy(out, in)
	return out
}

func (j *JobV2) moduleContext() context.Context {
	j.ctxMu.RLock()
	ctx := j.runCtx
	j.ctxMu.RUnlock()
	if ctx == nil {
		ctx = context.Background()
	}
	return j.moduleContextFrom(ctx)
}

// moduleContextFrom attaches the runtime-component service to a
// caller-supplied context (the detection path receives its context from
// the caller instead of the run context, which does not exist pre-Start).
func (j *JobV2) moduleContextFrom(ctx context.Context) context.Context {
	if j.runtimeService != nil {
		return runtimecomp.ContextWithService(ctx, j.runtimeService)
	}
	return ctx
}

func (j *JobV2) cancelRunContext() {
	j.ctxMu.RLock()
	cancel := j.cancelRun
	j.ctxMu.RUnlock()
	if cancel != nil {
		cancel()
	}
}

func (j *JobV2) setRunContext(ctx context.Context, cancel context.CancelFunc) {
	j.ctxMu.Lock()
	j.runCtx = ctx
	j.cancelRun = cancel
	j.ctxMu.Unlock()
}
