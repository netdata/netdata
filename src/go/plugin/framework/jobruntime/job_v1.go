// SPDX-License-Identifier: GPL-3.0-or-later

package jobruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/hostoutput"
	"github.com/netdata/netdata/go/plugins/plugin/framework/tickstate"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
)

type JobConfig struct {
	PluginName              string
	Name                    string
	ModuleName              string
	FullName                string
	Source                  string
	Module                  collectorapi.CollectorV1
	Labels                  map[string]string
	Out                     io.Writer
	CleanupOut              io.Writer // terminal cleanup sink; defaults to Out
	UpdateEvery             int
	CollectionOffset        time.Duration
	AutoDetectEvery         int
	Priority                int
	IsStock                 bool
	Vnode                   vnodes.VirtualNode
	VnodeName               string
	VnodeRevision           uint64
	VnodeMetadataRevision   uint64
	Publication             *hostoutput.Publisher
	VnodeLookup             VnodeLookup
	FunctionOnly            bool
	LifecycleErrorSanitizer func(error) error
}

func NewJob(cfg JobConfig) *Job {
	var buf bytes.Buffer

	if cfg.UpdateEvery == 0 {
		cfg.UpdateEvery = 1
	}
	if cfg.CleanupOut == nil {
		cfg.CleanupOut = cfg.Out
	}

	if cfg.Publication == nil {
		cfg.Publication = hostoutput.New()
	}
	j := &Job{
		publication:     cfg.Publication,
		hostCharts:      make(jobV1ChartInventory),
		autoDetectEvery: cfg.AutoDetectEvery,
		autoDetectTries: infTries,

		pluginName:       cfg.PluginName,
		name:             cfg.Name,
		moduleName:       cfg.ModuleName,
		fullName:         cfg.FullName,
		updateEvery:      cfg.UpdateEvery,
		collectionOffset: cfg.CollectionOffset,
		priority:         cfg.Priority,
		isStock:          cfg.IsStock,
		functionOnly:     cfg.FunctionOnly,
		module:           cfg.Module,
		labels:           cfg.Labels,
		out:              cfg.Out,
		cleanupOut:       cfg.CleanupOut,
		selfMetrics: newJobSelfMetrics(
			cfg.PluginName,
			cfg.ModuleName,
			cfg.Name,
			cfg.FullName,
			cfg.UpdateEvery,
			cfg.Labels,
		),
		stopCtrl:                newStopController(),
		tick:                    newCollectionTicks(cfg.CollectionOffset),
		buf:                     &buf,
		api:                     netdataapi.New(&buf),
		vnode:                   cfg.Vnode,
		vnodeName:               cfg.VnodeName,
		vnodeRevision:           cfg.VnodeRevision,
		vnodeMetadataRevision:   cfg.VnodeMetadataRevision,
		vnodeLookup:             cfg.VnodeLookup,
		lifecycleErrorSanitizer: cfg.LifecycleErrorSanitizer,
	}

	log := logger.New().With(jobLoggerAttrs(j.ModuleName(), j.Name(), cfg.Source)...)

	j.Logger = log
	if j.module != nil {
		moduleLog := log
		if sanitize := LifecycleLogMessageSanitizer(cfg.LifecycleErrorSanitizer); sanitize != nil {
			moduleLog = moduleLog.WithMessageSanitizer(sanitize)
		}
		j.module.GetBase().Logger = moduleLog
	}

	supplyConfiguredVnode(j.module, &j.vnode)
	return j
}

// Job represents a job. It's a module wrapper.
type Job struct {
	pluginName string
	name       string
	moduleName string
	fullName   string

	updateEvery      int
	collectionOffset time.Duration
	autoDetectEvery  int
	autoDetectTries  int
	priority         int
	labels           map[string]string

	*logger.Logger

	isStock      bool
	functionOnly bool

	module                  collectorapi.CollectorV1
	lifecycleErrorSanitizer func(error) error

	// running tracks whether the managed job loop is active.
	running atomic.Bool

	initialized bool
	panicked    atomic.Bool

	selfMetrics jobSelfMetrics
	charts      *collectorapi.Charts
	tick        chan collectionTick
	out         io.Writer
	cleanupOut  io.Writer
	buf         *bytes.Buffer
	api         *netdataapi.API

	publication    *hostoutput.Publisher
	hostOwner      *hostoutput.Owner
	hostGUID       string
	hostDefinition *hostoutput.Definition
	hostCharts     jobV1ChartInventory
	emission       jobV1Emission
	// vnodeMu covers current vnode state while collection refreshes it.
	vnodeMu               sync.RWMutex
	vnode                 vnodes.VirtualNode
	generatedVnode        bool // adopted from the collector, rather than supplied configuration
	vnodeName             string
	vnodeRevision         uint64
	vnodeMetadataRevision uint64
	vnodeLookup           VnodeLookup

	retries atomic.Int64

	stopCtrl stopController

	// moduleCleanup guards explicit accepted/rejected lifecycle cleanup to
	// exactly once.
	moduleCleanup sync.Once

	skipTracker tickstate.SkipTracker
}

type collectedMetrics struct {
	intMetrics   map[string]int64
	floatMetrics map[string]float64 // not used, only v2 collectors will have float metrics
}

func (cm *collectedMetrics) getValue(id string) (float64, bool) {
	if v, ok := cm.floatMetrics[id]; ok {
		return v, true
	}
	v, ok := cm.intMetrics[id]
	return float64(v), ok
}

// NetdataChartIDMaxLength is the chart ID max length. See RRD_ID_LENGTH_MAX in the netdata source code.
const NetdataChartIDMaxLength = 1200

// FullName returns job full name.
func (j *Job) FullName() string {
	return j.fullName
}

// ModuleName returns job module name.
func (j *Job) ModuleName() string {
	return j.moduleName
}

// Name returns job name.
func (j *Job) Name() string {
	return j.name
}

// AutoDetectionEvery returns the autodetection retry cadence.
func (j *Job) AutoDetectionEvery() int {
	return j.autoDetectEvery
}

// RetryAutoDetection returns whether it is needed to retry autodetection.
func (j *Job) RetryAutoDetection() bool {
	return retryAutoDetection(j.autoDetectEvery, j.autoDetectTries)
}

// AutoDetectionManaged leaves failure cleanup with the Job Manager factory.
func (j *Job) AutoDetectionManaged(ctx context.Context) (err error) {
	return j.autoDetection(ctx)
}

func (j *Job) autoDetection(ctx context.Context) (err error) {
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
		j.Errorf("init failed: %v", err)
		j.Unmute()
		return err
	}

	if rawErr := j.check(ctx); rawErr != nil {
		err = sanitizeLifecycleError(j.lifecycleErrorSanitizer, rawErr)
		j.Errorf("check failed: %v", err)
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

func (j *Job) refreshGeneratedVnode() {
	if j.vnodeName != "" || j.vnode.GUID != "" && !j.generatedVnode {
		return
	}
	vnode := j.module.VirtualNode()
	if vnode == nil || vnode.GUID == "" || vnode.Hostname == "" {
		return
	}
	next := *vnode
	if j.generatedVnode {
		if next.GUID != j.vnode.GUID && hostoutput.GUIDKey(next.GUID) != hostoutput.GUIDKey(j.vnode.GUID) {
			return
		}
		// Metadata refresh must not change the adopted routing identity or its spelling.
		next.GUID = j.vnode.GUID
	}
	if j.vnode.Equal(&next) {
		return
	}
	if j.generatedVnode {
		// An unusable refresh must not interrupt collection on the adopted target.
		if _, err := hostoutput.NewDefinition(netdataapi.HostInfo{
			GUID:     next.GUID,
			Hostname: next.Hostname,
			Labels:   next.HostLabels(),
		}); err != nil {
			return
		}
	}
	snapshot := next.Copy()
	j.vnodeMu.Lock()
	j.vnode = *snapshot
	j.generatedVnode = true
	j.vnodeMu.Unlock()
}

func (j *Job) refreshVnodeSnapshot() {
	if j.vnodeName == "" || j.vnodeLookup == nil {
		return
	}
	snapshot, ok := j.vnodeLookup(j.vnodeName)
	if !ok {
		return
	}
	j.applyVnodeSnapshot(snapshot)
}

func (j *Job) applyVnodeSnapshot(snapshot VnodeSnapshot) {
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

// Tick Tick.
func (j *Job) Tick(clock int) {
	j.TickAt(clock, time.Now())
}

func (j *Job) TickAt(clock int, at time.Time) {
	enqueueTickWithSkipLog(
		j.tick,
		collectionTick{clock: clock, at: at},
		j.functionOnly,
		j.updateEvery,
		int(j.retries.Load()),
		j.collectionOffset,
		&j.skipTracker,
		j.Logger,
	)
}

// IsRunning returns true if the job's main loop is currently running.
// This is safe to call from any goroutine.
func (j *Job) IsRunning() bool {
	return j.running.Load()
}

// Collector returns the underlying collector instance bound to this job.
func (j *Job) Collector() any {
	return j.module
}

// StartManaged starts the collector loop while leaving Cleanup ownership with
// the caller. It acknowledges readiness only after the loop has published its
// running state.
func (j *Job) StartManaged(run *ManagedRun) {
	j.stopCtrl.markStarted()
	j.running.Store(true)
	run.Ready()
	if j.functionOnly {
		j.Info("started in function-only mode")
	} else {
		j.Infof("started, data collection interval %ds", j.updateEvery)
	}
	defer func() {
		run.Stop(nil)
		j.running.Store(false)
		j.stopCtrl.markStopped()
		j.Info("stopped")
	}()
	var delay collectionDelay
	var lastRunStopped time.Time
	defer delay.stop()

LOOP:
	for {
		select {
		case <-j.stopCtrl.stopCh:
			break LOOP
		case <-run.Context().Done():
			break LOOP
		case tick := <-j.tick:
			if j.functionOnly {
				continue
			}
			if j.collectionOffset > 0 && skipOverlappingCollection(tick, lastRunStopped, j.updateEvery, &j.skipTracker, j.Logger) {
				continue
			}
			if !j.shouldCollect(tick.clock) {
				continue
			}
			if j.collectionOffset > 0 && !delay.wait(run.Context(), j.stopCtrl.stopCh, tick.at) {
				return
			}
			markRunStartWithResumeLog(&j.skipTracker, j.Logger)
			j.runOnce()
			lastRunStopped = time.Now()
			j.skipTracker.MarkRunStop(lastRunStopped)
		}
	}
}

// Stop stops job main loop. It blocks until the job is stopped.
func (j *Job) Stop() {
	j.stopCtrl.stopAndWait()
}

func (j *Job) shouldCollect(clock int) bool {
	return shouldCollectWithPenalty(clock, j.updateEvery, int(j.retries.Load()))
}

func (j *Job) disableAutoDetection() {
	disableAutoDetection(&j.autoDetectEvery)
}

func (j *Job) cleanupModule() {
	j.moduleCleanup.Do(func() { j.module.Cleanup(context.TODO()) })
}

func (j *Job) Cleanup() {
	defer j.clearOutputState()
	j.cleanupModule()
	j.buf.Reset()
	if !collectorapi.ShouldObsoleteCharts() {
		return
	}
	if len(j.hostCharts) > 0 {
		j.api.HOST(j.hostGUID)
		j.hostCharts.cleanup(j.api)
	}
	hostBytes := j.buf.Len()
	j.selfMetrics.cleanup(j.api)
	if j.buf.Len() > 0 {
		if _, err := commitHostOutput(j.cleanupOut, hostoutput.Request{
			Owner:      j.hostOwner,
			Definition: j.hostDefinition,
			Payload:    j.buf.Bytes()[:hostBytes],
			Tail:       j.buf.Bytes()[hostBytes:],
			Cleanup:    true,
		}, nil); err != nil {
			j.Errorf("cleanup output failed: %v", err)
		}
	}
	j.buf.Reset()
}

// CleanupRejected releases a constructed job without emitting cleanup output.
func (j *Job) CleanupRejected() {
	defer j.clearOutputState()
	j.cleanupModule()
	j.buf.Reset()
}

func (j *Job) init(ctx context.Context) error {
	if j.initialized {
		return nil
	}

	if err := j.module.Init(ctx); err != nil {
		return err
	}

	j.initialized = true

	return nil
}

func (j *Job) check(ctx context.Context) error {
	if err := j.module.Check(ctx); err != nil {
		consumeAutoDetectTry(&j.autoDetectTries)
		return err
	}
	return nil
}

func (j *Job) postCheck() error {
	j.charts = j.module.Charts()
	if j.charts == nil && !j.functionOnly {
		j.Error("nil charts")
		return errors.New("nil charts")
	}
	if j.charts != nil {
		if err := collectorapi.CheckCharts(*j.charts...); err != nil {
			return err
		}
	}
	return nil
}

func (j *Job) runOnce() {
	defer j.ResetAllOnce()
	curTime := time.Now()
	sample := netdataapi.NewSampleTime(curTime)
	j.refreshVnodeSnapshot()
	metrics := j.collect()
	if j.panicked.Load() {
		return
	}
	j.refreshGeneratedVnode()
	tx, err := j.prepareEmission(curTime, sample)
	if err != nil {
		j.retries.Add(1)
		j.Warningf("prepare vnode host info failed: %v", err)
		return
	}
	j.buf.Reset()
	defer func() {
		_ = tx.Abort()
		j.buf.Reset()
	}()
	if tx.processMetrics(metrics) {
		j.retries.Store(0)
	} else {
		j.retries.Add(1)
	}
	owner, definition := tx.owner, tx.definition
	if tx.hostBytes == 0 {
		owner = nil
		definition = nil
	}
	if _, err := commitHostOutput(j.out, hostoutput.Request{
		Owner:      owner,
		Definition: definition,
		Payload:    j.buf.Bytes(),
	}, tx); err != nil {
		poisonJobOutput(j.out, err)
		j.Errorf("collection output failed: %v", err)
	}
}

func (j *Job) collect() collectedMetrics {
	j.panicked.Store(false)
	defer func() {
		if r := recover(); r != nil {
			j.panicked.Store(true)
			err := sanitizeLifecycleError(j.lifecycleErrorSanitizer, fmt.Errorf("panic %v", r))
			j.Errorf("PANIC: %v", err)
			if logger.Level.Enabled(slog.LevelDebug) {
				j.Errorf("STACK: %s", debug.Stack())
			}
		}
	}()

	var mx collectedMetrics
	mx.intMetrics = j.module.Collect(context.TODO())

	return mx
}

func getChartType(chart *collectorapi.Chart, j *Job) string {
	if chart.CachedType() != "" {
		return chart.CachedType()
	}
	typ := j.FullName()
	if chart.IDSep {
		if i := strings.IndexByte(chart.ID, '.'); i != -1 {
			typ += "_" + chart.ID[:i]
		}
	}
	if chart.OverModule != "" {
		if suffix, ok := strings.CutPrefix(typ, j.ModuleName()); ok {
			typ = chart.OverModule + suffix
		}
	}
	return typ
}

func getChartID(chart *collectorapi.Chart) string {
	if chart.CachedID() != "" {
		return chart.CachedID()
	}
	if chart.IDSep {
		if i := strings.IndexByte(chart.ID, '.'); i != -1 {
			return chart.ID[i+1:]
		}
	}
	return chart.ID
}

func durationTo(duration time.Duration, to time.Duration) int {
	return int(int64(duration) / (int64(to) / int64(time.Nanosecond)))
}

func firstNotEmpty(val1, val2 string) string {
	if val1 != "" {
		return val1
	}
	return val2
}

func handleZero(v int) int {
	if v == 0 {
		return 1
	}
	return v
}

func cleanPluginName(name string) string {
	r := strings.NewReplacer(" ", "_", ".", "_")
	return r.Replace(name)
}
