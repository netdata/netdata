// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/containment"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/joboutput"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/ownershipgate"
	"github.com/netdata/netdata/go/plugins/plugin/agent/secrets/secretstore"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/stretchr/testify/require"
)

// gateFakeConsumer stands in for ownership.Consumer: decisions are set per
// unit ID by the test, and a decision change calls the gate's OnChange for
// every job holding the unit, as the consumer's Run goroutine does.
type gateFakeConsumer struct {
	mu         sync.Mutex
	gate       *ownershipgate.Gate
	keys       map[string]ownership.Unit
	decisions  map[string]ownership.Decision // by unit ID
	collecting map[string]bool
	reports    map[string][]bool // every SetCollecting of a held key, in order
	sets       int
	history    []string       // the unit ID of every Set, in order
	removes    map[string]int // releases of a held key
	// onDecision, when set, sees every decision read, outside the lock.
	onDecision func(key string, d ownership.Decision)
}

func newGateFakeConsumer() *gateFakeConsumer {
	return &gateFakeConsumer{
		keys:       make(map[string]ownership.Unit),
		decisions:  make(map[string]ownership.Decision),
		collecting: make(map[string]bool),
		reports:    make(map[string][]bool),
		removes:    make(map[string]int),
	}
}

func (f *gateFakeConsumer) decisionLocked(unitID string) ownership.Decision {
	if d, ok := f.decisions[unitID]; ok {
		return d
	}
	return ownership.Decision{
		Answer: ownership.StatusNone,
	}
}

func (f *gateFakeConsumer) Set(key string, u ownership.Unit) ownership.Decision {
	f.mu.Lock()
	defer f.mu.Unlock()
	if prev, ok := f.keys[key]; !ok || prev.ID != u.ID {
		f.collecting[key] = false
	}
	f.keys[key] = u
	f.sets++
	f.history = append(f.history, u.ID)
	return f.decisionLocked(u.ID)
}

// setUnits returns the unit IDs of the Sets after the first mark ones.
func (f *gateFakeConsumer) setUnits(mark int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.history[mark:])
}

func (f *gateFakeConsumer) SetCollecting(key string, collecting bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.keys[key]; ok {
		f.collecting[key] = collecting
		f.reports[key] = append(f.reports[key], collecting)
	}
}

func (f *gateFakeConsumer) Remove(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.keys[key]; ok {
		f.removes[key]++
	}
	delete(f.keys, key)
	delete(f.collecting, key)
}

// released counts the releases of the key's registration.
func (f *gateFakeConsumer) released(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.removes[key]
}

func (f *gateFakeConsumer) Decision(key string) (ownership.Decision, bool) {
	f.mu.Lock()
	u, ok := f.keys[key]
	if !ok {
		f.mu.Unlock()
		return ownership.Decision{}, false
	}
	d := f.decisionLocked(u.ID)
	hook := f.onDecision
	f.mu.Unlock()
	if hook != nil {
		hook(key, d)
	}
	return d, true
}

func (f *gateFakeConsumer) Run(ctx context.Context) { <-ctx.Done() }

// set changes the decision of a unit without notifying.
func (f *gateFakeConsumer) set(unitID string, collect bool, answer ownership.Status) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.decisions[unitID] = ownership.Decision{
		Collect: collect,
		Answer:  answer,
	}
}

// onceReadFrom calls change once, from the first decision read that answers
// collect and is made under the named function. A rename of that function
// makes the read never match, which the caller's wait reports.
func (f *gateFakeConsumer) onceReadFrom(function string, collect bool, change func(key string)) (fired func() bool) {
	var done atomic.Bool
	f.mu.Lock()
	f.onDecision = func(key string, d ownership.Decision) {
		if d.Collect != collect || !calledFrom(function) || !done.CompareAndSwap(false, true) {
			return
		}
		change(key)
	}
	f.mu.Unlock()
	return done.Load
}

// calledFrom reports whether a function whose name contains name is on the
// caller's stack.
func calledFrom(name string) bool {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		frame, more := frames.Next()
		if strings.Contains(frame.Function, name) {
			return true
		}
		if !more {
			return false
		}
	}
}

// decide sets the decision of a unit and notifies the jobs holding it.
func (f *gateFakeConsumer) decide(unitID string, collect bool, answer ownership.Status) {
	f.mu.Lock()
	f.decisions[unitID] = ownership.Decision{
		Collect: collect,
		Answer:  answer,
	}
	var keys []string
	for key, u := range f.keys {
		if u.ID == unitID {
			keys = append(keys, key)
		}
	}
	f.mu.Unlock()
	for _, key := range keys {
		f.gate.OnChange(key)
	}
}

func (f *gateFakeConsumer) grant(unitID string) { f.decide(unitID, true, ownership.StatusOwned) }
func (f *gateFakeConsumer) lose(unitID string)  { f.decide(unitID, false, ownership.StatusStandby) }

func (f *gateFakeConsumer) registered(key string) (ownership.Unit, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.keys[key]
	return u, ok
}

func (f *gateFakeConsumer) isCollecting(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.collecting[key]
}

// collectingReports returns the SetCollecting values reported for key.
func (f *gateFakeConsumer) collectingReports(key string) []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reports[key])
}

func (f *gateFakeConsumer) setCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sets
}

// gateProbe counts collector lifecycle calls and can hold Create, Init and
// Cleanup.
type gateProbe struct {
	creates atomic.Int64
	inits   atomic.Int64
	checks  atomic.Int64

	mu      sync.Mutex
	hold    chan struct{} // Init waits on it when set
	entered chan struct{}

	createHold     chan struct{} // Create waits on it when set
	createEntered  chan struct{}
	cleanupHold    chan struct{} // Cleanup waits on it when set
	cleanupEntered chan struct{}
	failCheck      atomic.Bool // every Check fails; a job whose option_str is unreachableOption always fails it
	// nodeGUID, when set, is the node every created collector declares.
	nodeGUID atomic.Pointer[string]

	// activationDependencies makes the module validate a changed binding
	// before activation (admission), which yields the job graph claim.
	activationDependencies bool
	// dependencyMissing makes the module's named activation dependency
	// (browser "b") unready; it is declared with activationDependencies.
	dependencyMissing atomic.Bool
	admissionHold     chan struct{} // the next admission waits on it when set
	admissionEntered  chan struct{}
	lifecycle         []byte // 'B' for every build, 'A' for every admission, in order

	// charts makes the V1 collector emit a chart on every collection.
	charts bool
	// v2 makes the module a V2 collector that emits a chart on every
	// collection; Init, Check and their holds behave as the V1 one's.
	v2 bool
	// jobConfigLifecycle, when set, is the module's job config lifecycle.
	jobConfigLifecycle collectorapi.JobConfigLifecycle
}

// waitInit counts an Init and waits while Init is held.
func (p *gateProbe) waitInit(ctx context.Context) error {
	p.inits.Add(1)
	p.mu.Lock()
	hold, entered := p.hold, p.entered
	p.mu.Unlock()
	if hold != nil {
		entered <- struct{}{}
		select {
		case <-hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// gateV2Collector is the probe's module as a V2 collector.
type gateV2Collector struct {
	collectorapi.Base
	probe  *gateProbe
	config collectorapi.MockConfiguration
	store  metrix.CollectorStore
	value  metrix.SnapshotGauge
}

func (c *gateV2Collector) Init(ctx context.Context) error { return c.probe.waitInit(ctx) }
func (c *gateV2Collector) Check(context.Context) error {
	c.probe.checks.Add(1)
	if c.probe.failCheck.Load() || c.config.OptionStr == unreachableOption {
		return errors.New("target is unreachable")
	}
	return nil
}
func (c *gateV2Collector) Collect(context.Context) error {
	c.value.Observe(1)
	return nil
}
func (*gateV2Collector) Cleanup(context.Context)              {}
func (c *gateV2Collector) Configuration() any                 { return &c.config }
func (c *gateV2Collector) MetricStore() metrix.CollectorStore { return c.store }
func (*gateV2Collector) ChartTemplateYAML() string {
	return `version: v1
groups:
  - family: gate
    metrics: [value]
    charts:
      - context: gate.value
        title: Value
        units: value
        dimensions:
          - selector: value
            name: value
`
}

// unreachableOption is the option_str of a job whose Check always fails.
const unreachableOption = "unreachable"

// gateDeclaringCollector declares a fixed node GUID as its target.
type gateDeclaringCollector struct {
	*collectorapi.MockCollectorV1
	// Config receives the job's configuration: the embedded collector is a
	// pointer, which the decoder does not inline.
	Config collectorapi.MockConfiguration `yaml:",inline" json:""`
	guid   string
}

func (c *gateDeclaringCollector) TargetIdentity(func(any) error) (ownershipunit.TargetIdentity, error) {
	return ownershipunit.TargetIdentity{
		NodeGUID: c.guid,
	}, nil
}

func (p *gateProbe) holdCreate() (entered <-chan struct{}, release func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	hold, in := make(chan struct{}), make(chan struct{}, 1)
	p.createHold, p.createEntered = hold, in
	var once sync.Once
	return in, func() {
		once.Do(func() {
			p.mu.Lock()
			p.createHold = nil
			p.mu.Unlock()
			close(hold)
		})
	}
}

func (p *gateProbe) holdCleanup() (entered <-chan struct{}, release func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	hold, in := make(chan struct{}), make(chan struct{}, 1)
	p.cleanupHold, p.cleanupEntered = hold, in
	var once sync.Once
	return in, func() {
		once.Do(func() {
			p.mu.Lock()
			p.cleanupHold = nil
			p.mu.Unlock()
			close(hold)
		})
	}
}

func (p *gateProbe) holdInit() (entered <-chan struct{}, release func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	hold, in := make(chan struct{}), make(chan struct{}, 1)
	p.hold, p.entered = hold, in
	var once sync.Once
	return in, func() {
		once.Do(func() {
			p.mu.Lock()
			p.hold = nil
			p.mu.Unlock()
			close(hold)
		})
	}
}

// holdAdmission holds the next admission of the module's jobs.
func (p *gateProbe) holdAdmission() (entered <-chan struct{}, release func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	hold, in := make(chan struct{}), make(chan struct{}, 1)
	p.admissionHold, p.admissionEntered = hold, in
	var once sync.Once
	return in, func() { once.Do(func() { close(hold) }) }
}

// lifecycleSince returns the builds and admissions after the first mark.
func (p *gateProbe) lifecycleSince(mark int) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return string(p.lifecycle[mark:])
}

func (p *gateProbe) lifecycleMark() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.lifecycle)
}

// observeLifecycle records a build or an admission, and holds an admission
// while holdAdmission asks for it.
func (p *gateProbe) observeLifecycle() {
	var event byte
	switch {
	case calledFrom("(*Factory).buildV1"), calledFrom("(*Factory).buildV2"):
		event = 'B'
	case calledFrom("(*Factory).ValidateConfig"):
		event = 'A'
	default:
		return
	}
	p.mu.Lock()
	p.lifecycle = append(p.lifecycle, event)
	hold, entered := p.admissionHold, p.admissionEntered
	if event == 'A' {
		p.admissionHold = nil
	}
	p.mu.Unlock()
	if event == 'A' && hold != nil {
		entered <- struct{}{}
		<-hold
	}
}

func (p *gateProbe) creator() collectorapi.Creator {
	creator := p.collectorCreator()
	if p.v2 {
		creator.Create = nil
		creator.CreateV2 = func() collectorapi.CollectorV2 {
			p.creates.Add(1)
			p.observeLifecycle()
			store := metrix.NewCollectorStore()
			return &gateV2Collector{
				probe: p,
				store: store,
				value: store.Write().SnapshotMeter("").Gauge("value"),
			}
		}
	}
	creator.JobConfigLifecycle = p.jobConfigLifecycle
	if p.activationDependencies {
		creator.ActivationDependencies = func(map[string]any) ([]collectorapi.ActivationDependency, error) {
			return []collectorapi.ActivationDependency{{
				Kind: "browser",
				Name: "b",
				Ready: func() error {
					if p.dependencyMissing.Load() {
						return errors.New("browser b is not ready")
					}
					return nil
				},
			}}, nil
		}
	}
	return creator
}

func (p *gateProbe) collectorCreator() collectorapi.Creator {
	return collectorapi.Creator{
		Config:          func() any { return &collectorapi.MockConfiguration{} },
		JobConfigSchema: collectorapi.MockConfigSchema,
		Create: func() collectorapi.CollectorV1 {
			p.creates.Add(1)
			p.observeLifecycle()
			p.mu.Lock()
			hold, entered := p.createHold, p.createEntered
			p.mu.Unlock()
			if hold != nil {
				entered <- struct{}{}
				<-hold
			}
			c := &collectorapi.MockCollectorV1{}
			var declaring *gateDeclaringCollector
			unreachable := func() bool {
				if declaring != nil {
					return declaring.Config.OptionStr == unreachableOption
				}
				return c.Config.OptionStr == unreachableOption
			}
			c.InitFunc = p.waitInit
			c.CheckFunc = func(context.Context) error {
				p.checks.Add(1)
				if p.failCheck.Load() || unreachable() {
					return errors.New("target is unreachable")
				}
				return nil
			}
			c.CleanupFunc = func(context.Context) {
				p.mu.Lock()
				hold, entered := p.cleanupHold, p.cleanupEntered
				p.mu.Unlock()
				if hold != nil {
					entered <- struct{}{}
					<-hold
				}
			}
			c.ChartsFunc = func() *collectorapi.Charts {
				if !p.charts {
					return &collectorapi.Charts{}
				}
				return &collectorapi.Charts{{
					ID:    "value",
					Title: "Value",
					Units: "value",
					Dims:  collectorapi.Dims{{ID: "x"}},
				}}
			}
			c.CollectFunc = func(context.Context) map[string]int64 { return map[string]int64{"x": 1} }
			if guid := p.nodeGUID.Load(); guid != nil {
				declaring = &gateDeclaringCollector{
					MockCollectorV1: c,
					guid:            *guid,
				}
				return declaring
			}
			return c
		},
	}
}

type gateHarness struct {
	t          testing.TB
	consumer   *gateFakeConsumer
	gate       *ownershipgate.Gate
	probe      *gateProbe
	output     *processSynchronizedBuffer
	diagnostic *recordingCompositionDiagnosticObserver
	generation *runGeneration
	uid        atomic.Int64
	runs       uint64
	clock      int
	clockGate  *gateClock
	check      *checkingGate // the current run's checking gate; nil with a real consumer

	invariantStop chan struct{}
	invariantDone chan struct{}
	sawStandby    atomic.Bool
	// modules are registered next to the probe's "test" module.
	modules collectorapi.Registry
	// ungated runs have no ownership gate: no job is shared.
	ungated bool
	// secrets, when set, replaces the runs' secret configuration.
	secrets *SecretsConfig
	// restores runs leave it to the Agent to enable or restore their jobs.
	restores bool
}

func newGateHarness(t testing.TB, configs ...confgroup.Config) *gateHarness {
	t.Helper()
	return newGateHarnessWith(t, nil, configs...)
}

// newGateHarnessWith is newGateHarness with the probe set up by setup before
// the first run starts.
func newGateHarnessWith(t testing.TB, setup func(*gateProbe), configs ...confgroup.Config) *gateHarness {
	t.Helper()
	return newGateHarnessWithModules(t, setup, nil, configs...)
}

// newUngatedHarness is newGateHarnessWith for runs without an ownership
// gate.
func newUngatedHarness(t testing.TB, setup func(*gateProbe)) *gateHarness {
	t.Helper()
	gate, err := ownershipgate.NewWithConsumer(ownershipgate.Config{PluginName: "go.d"}, newGateFakeConsumer())
	require.NoError(t, err)
	return startGateHarnessWith(t, &gateHarness{ungated: true}, gate, nil, setup)
}

// newGateHarnessWithModules is newGateHarnessWith with modules registered
// next to the probe's.
func newGateHarnessWithModules(t testing.TB, setup func(*gateProbe), modules collectorapi.Registry, configs ...confgroup.Config) *gateHarness {
	t.Helper()
	return newFakeConsumerHarness(t, &gateHarness{modules: modules}, setup, configs...)
}

// newGateHarnessWithStore is newGateHarness with the secret store
// vault:main, which resolves every key to its value.
func newGateHarnessWithStore(t testing.TB) *gateHarness {
	t.Helper()
	creators, err := secretstore.NewCreatorCatalog([]secretstore.Creator{{
		Kind:   secretstore.KindVault,
		Schema: `{}`,
		Create: func() secretstore.Store { return &processSecretStore{} },
	}})
	require.NoError(t, err)
	secrets := testRunSecrets(t)
	secrets.Providers.Creators = creators
	secrets.Initial = []secretstore.Config{{
		"name":            "main",
		"kind":            string(secretstore.KindVault),
		"value":           "old",
		"__source__":      confgroup.TypeUser,
		"__source_type__": confgroup.TypeUser,
	}}
	h := newFakeConsumerHarness(t, &gateHarness{secrets: secrets}, nil)
	// A Store command is answered as busy while the initial Store is still being acquired.
	h.output.waitContains(t, "CONFIG go.d:secretstore:vault:main create running ")
	attempts := h.generation.discovery.BuildContext.Attempts.(*containment.Authority)
	require.Eventually(t, func() bool { return attempts.Census().Active == 0 }, 5*time.Second, time.Millisecond)
	return h
}

// newFakeConsumerHarness starts h over a gate whose consumer is a
// gateFakeConsumer and whose clock the test drives.
func newFakeConsumerHarness(t testing.TB, h *gateHarness, setup func(*gateProbe), configs ...confgroup.Config) *gateHarness {
	t.Helper()
	consumer := newGateFakeConsumer()
	clock := &gateClock{
		now: time.Unix(1000, 0),
	}
	gate, err := ownershipgate.NewWithConsumer(ownershipgate.Config{
		PluginName: "go.d",
		Now:        clock.Now,
	}, consumer)
	require.NoError(t, err)
	consumer.gate = gate
	h.clockGate = clock
	return startGateHarnessWith(t, h, gate, consumer, setup, configs...)
}

// startGateHarness runs gate and its first run generation. consumer is nil
// when the gate owns a real consumer; setup, when set, prepares the probe.
func startGateHarness(
	t testing.TB,
	gate *ownershipgate.Gate,
	consumer *gateFakeConsumer,
	setup func(*gateProbe),
	configs ...confgroup.Config,
) *gateHarness {
	t.Helper()
	return startGateHarnessWith(t, &gateHarness{}, gate, consumer, setup, configs...)
}

func startGateHarnessWith(
	t testing.TB,
	h *gateHarness,
	gate *ownershipgate.Gate,
	consumer *gateFakeConsumer,
	setup func(*gateProbe),
	configs ...confgroup.Config,
) *gateHarness {
	t.Helper()
	h.t, h.consumer, h.gate = t, consumer, gate
	h.probe, h.output = &gateProbe{}, newProcessSynchronizedBuffer()
	h.diagnostic = &recordingCompositionDiagnosticObserver{}
	if setup != nil {
		setup(h.probe)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); gate.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	h.startRun(configs...)
	return h
}

// startRun starts the next run generation over the same gate, as a plugin
// reload does.
func (h *gateHarness) startRun(configs ...confgroup.Config) {
	t := h.t
	t.Helper()
	frames, err := lifecycle.NewFrameOwner(h.output)
	require.NoError(t, err)
	jobs := testRunJobServices(t)
	jobs.Defaults = confgroup.Registry{
		"test": {UpdateEvery: 1},
	}
	var check *checkingGate
	if !h.ungated {
		jobs.Ownership = h.gate
	}
	if h.consumer != nil && !h.ungated {
		check = &checkingGate{
			t: t,
		}
		jobs.wrapOwnership = func(run joboutput.OwnershipGate) joboutput.OwnershipGate {
			check.OwnershipGate = run
			return check
		}
	}
	h.runs++
	discovery := testRunDiscoveryServices(t, configs...)
	discovery.BuildContext.Registry = jobs.Defaults
	discovery.AutoEnable = discovery.AutoEnable && !h.restores
	secrets := h.secrets
	if secrets == nil {
		secrets = testRunSecrets(t)
	}
	generation, err := newTestRunGeneration(t, runGenerationConfig{
		Secrets:           secrets,
		Generation:        h.runs,
		ShutdownTimeout:   3 * time.Second,
		UIDs:              lifecycle.NewUIDLedger(),
		Frames:            frames,
		Modules:           h.registry(),
		Jobs:              jobs,
		Discovery:         discovery,
		DependencySources: []DependencySource{h.gate},
		Diagnostics:       h.diagnostic,
	})
	require.NoError(t, err)
	if check != nil {
		check.records.Store(generation.dyncfg)
		check.active.Store(true)
		h.check = check
	}
	require.NoError(t, generation.start(context.Background()))
	h.generation = generation
	t.Cleanup(func() { h.stopRunOf(generation) })
	h.startInvariant(generation)
}

func (h *gateHarness) registry() collectorapi.Registry {
	registry := collectorapi.Registry{
		"test": h.probe.creator(),
	}
	maps.Copy(registry, h.modules)
	return registry
}

func (h *gateHarness) stopRunOf(generation *runGeneration) {
	if h.generation == generation {
		h.stopInvariant()
		if h.check != nil {
			h.check.active.Store(false)
		}
	}
	generation.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(h.t, generation.Wait(ctx))
}

func (h *gateHarness) stopRun() { h.stopRunOf(h.generation) }

// startInvariant samples the job graph: standby is published, never stored.
func (h *gateHarness) startInvariant(generation *runGeneration) {
	h.invariantStop, h.invariantDone = make(chan struct{}), make(chan struct{})
	stop, done := h.invariantStop, h.invariantDone
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
			if record, ok := generation.vnodes.graph.Lookup(gateJobID); ok &&
				record.Status == dyncfg.StatusStandby.String() {
				h.sawStandby.Store(true)
			}
		}
	}()
}

func (h *gateHarness) stopInvariant() {
	if h.invariantStop == nil {
		return
	}
	close(h.invariantStop)
	<-h.invariantDone
	h.invariantStop = nil
	require.False(h.t, h.sawStandby.Load(), "standby was written to the job graph")
}

const (
	gateJobID    = "test_job"
	gateExternal = "go.d:collector:test:job"
	gateUnitName = "unit-a"
)

var gateUnitID = ownershipunit.TypeManual + ":" + gateUnitName

var resultCodeRE = regexp.MustCompile(`FUNCTION_RESULT_BEGIN (\S+) (\d+) `)

// command runs one DynCfg command and returns its reply code.
func (h *gateHarness) command(args []string, payload string) int {
	h.t.Helper()
	code, _ := h.reply(args, payload)
	return code
}

// reply runs one DynCfg command and returns its reply code and body.
func (h *gateHarness) reply(args []string, payload string) (int, string) {
	t := h.t
	t.Helper()
	uid := h.submit(args, payload)
	h.output.waitContains(t, "FUNCTION_RESULT_BEGIN "+uid+" ")
	return h.result(uid)
}

func (h *gateHarness) submit(args []string, payload string) string {
	t := h.t
	t.Helper()
	uid := fmt.Sprintf("gate-%d", h.uid.Add(1))
	request := jobmgr.Request{
		UID:          uid,
		Route:        "config",
		Source:       lifecycle.SourceFunction,
		Args:         args,
		CallerSource: "user=test",
	}
	if payload != "" {
		request.HasPayload, request.Payload, request.ContentType = true, []byte(payload), "application/json"
	}
	require.NoError(t, h.generation.kernel.Submit(t.Context(), request))
	return uid
}

func (h *gateHarness) result(uid string) (int, string) {
	t := h.t
	t.Helper()
	output := h.output.String()
	begin := strings.Index(output, "FUNCTION_RESULT_BEGIN "+uid+" ")
	require.GreaterOrEqual(t, begin, 0)
	match := resultCodeRE.FindStringSubmatch(output[begin:])
	require.NotNil(t, match)
	var code int
	_, err := fmt.Sscan(match[2], &code)
	require.NoError(t, err)
	body := output[begin:]
	body = body[strings.Index(body, "\n")+1:]
	body = body[:strings.Index(body, "FUNCTION_RESULT_END")]
	return code, body
}

// frameAfterResult returns the status of the first status frame published
// after the reply of uid, or "" when there is none.
func (h *gateHarness) frameAfterResult(uid string) string {
	output := h.output.String()
	begin := strings.Index(output, "FUNCTION_RESULT_BEGIN "+uid+" ")
	if begin < 0 {
		return ""
	}
	rest := output[begin:]
	at := strings.Index(rest, "CONFIG "+gateExternal+" status ")
	if at < 0 {
		return ""
	}
	fields := strings.Fields(rest[at:])
	return fields[3]
}

// addShared adds and enables the DynCfg job "job" with ha set.
func (h *gateHarness) addShared(extra string) {
	h.t.Helper()
	payload := `{"update_every":1,"ha":{"name":"` + gateUnitName + `"}` + extra + `}`
	require.Equal(h.t, 202, h.command([]string{"go.d:collector:test", "add", "job"}, payload))
	require.Equal(h.t, 202, h.command([]string{gateExternal, "enable"}, ""))
}

func (h *gateHarness) graphStatus() string {
	record, ok := h.generation.vnodes.graph.Lookup(gateJobID)
	if !ok {
		return ""
	}
	return record.Status
}

func (h *gateHarness) waitGraph(want dyncfg.Status) {
	h.t.Helper()
	require.Eventually(h.t, func() bool { return h.graphStatus() == want.String() }, 5*time.Second, time.Millisecond,
		"graph status %q, want %q; output=%q", h.graphStatus(), want, h.output.String())
	h.claimsAgree()
}

// statusFrames returns the published statuses of the job, in order.
func (h *gateHarness) statusFrames() []string {
	var statuses []string
	for _, line := range strings.Split(h.output.String(), "\n") {
		fields := strings.Fields(line)
		switch {
		case len(fields) >= 4 && fields[0] == "CONFIG" && fields[1] == gateExternal && fields[2] == "status":
			statuses = append(statuses, fields[3])
		case len(fields) >= 4 && fields[0] == "CONFIG" && fields[1] == gateExternal && fields[2] == "create":
			statuses = append(statuses, fields[3])
		}
	}
	return statuses
}

func (h *gateHarness) lastStatus() string {
	statuses := h.statusFrames()
	if len(statuses) == 0 {
		return ""
	}
	return statuses[len(statuses)-1]
}

func (h *gateHarness) waitPublished(want dyncfg.Status) {
	h.t.Helper()
	require.Eventually(h.t, func() bool { return h.lastStatus() == want.String() }, 5*time.Second, time.Millisecond,
		"published %v, want %q", h.statusFrames(), want)
	h.claimsAgree()
}

// waitPublishedSince waits until the job publishes want after the output
// offset mark.
func (h *gateHarness) waitPublishedSince(mark int, want dyncfg.Status) {
	h.t.Helper()
	frame := "CONFIG " + gateExternal + " status " + want.String()
	require.Eventually(h.t, func() bool { return strings.Contains(h.output.String()[mark:], frame) }, 5*time.Second,
		time.Millisecond, "published %v, want %q", h.statusFrames(), want)
}

func (h *gateHarness) waitRegistered() {
	h.t.Helper()
	require.Eventually(
		h.t,
		func() bool { _, ok := h.consumer.registered(gateJobID); return ok },
		5*time.Second,
		time.Millisecond,
	)
}

// standby waits until the shared job waits in standby.
func (h *gateHarness) standby() {
	h.t.Helper()
	h.waitRegistered()
	h.waitGraph(dyncfg.StatusAccepted)
	h.waitPublished(dyncfg.StatusStandby)
}

// running waits until the shared job runs and its runtime is reported.
func (h *gateHarness) running() {
	h.t.Helper()
	h.waitGraph(dyncfg.StatusRunning)
	h.waitPublished(dyncfg.StatusRunning)
	require.Eventually(h.t, func() bool { return h.consumer.isCollecting(gateJobID) }, 5*time.Second, time.Millisecond)
}

func (h *gateHarness) noMoreProbes(inits, checks int64) {
	h.t.Helper()
	require.Equal(h.t, inits, h.probe.inits.Load(), "Init calls")
	require.Equal(h.t, checks, h.probe.checks.Load(), "Check calls")
}

// tick advances the process clock by seconds, driving automatic retries.
func (h *gateHarness) tick(seconds int) {
	h.t.Helper()
	for range seconds {
		h.clock++
		require.NoError(h.t, h.generation.scheduler.Tick(h.t.Context(), h.clock))
	}
}
