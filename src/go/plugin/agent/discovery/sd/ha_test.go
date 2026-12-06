// SPDX-License-Identifier: GPL-3.0-or-later

package sd

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/sd/pipeline"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/ownershipgate"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/functions"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

// scriptedConsumer stands in for the coordinator side of the ownership
// consumer behind a real ownership gate: the test answers units, the gate
// and the pipelines react as they would to provider answers.
type scriptedConsumer struct {
	mu         sync.Mutex
	units      map[string]string // key → unit ID
	answers    map[string]bool   // unit ID → collect, once answered
	collecting map[string]bool
	removed    []string
	onChange   func(key string)
}

func newScriptedConsumer() *scriptedConsumer {
	return &scriptedConsumer{
		units:      make(map[string]string),
		answers:    make(map[string]bool),
		collecting: make(map[string]bool),
	}
}

func (c *scriptedConsumer) Set(key string, u ownership.Unit) ownership.Decision {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.units[key] = u.ID
	return c.decisionLocked(u.ID)
}

func (c *scriptedConsumer) SetCollecting(key string, collecting bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.collecting[key] = collecting
}

func (c *scriptedConsumer) Remove(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.units, key)
	delete(c.collecting, key)
	c.removed = append(c.removed, key)
}

func (c *scriptedConsumer) removals() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.removed)
}

func (c *scriptedConsumer) Decision(key string) (ownership.Decision, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id, ok := c.units[key]
	if !ok {
		return ownership.Decision{}, false
	}
	return c.decisionLocked(id), true
}

func (c *scriptedConsumer) decisionLocked(id string) ownership.Decision {
	collect, answered := c.answers[id]
	switch {
	case !answered:
		return ownership.Decision{Answer: ownership.StatusNone}
	case collect:
		return ownership.Decision{Collect: true, Answer: ownership.StatusOwned}
	default:
		return ownership.Decision{Answer: ownership.StatusStandby}
	}
}

func (c *scriptedConsumer) Run(ctx context.Context) { <-ctx.Done() }

// answer answers the unit of key and reports the change for every key of
// the unit, as the consumer does.
func (c *scriptedConsumer) answer(t *testing.T, key string, collect bool) {
	t.Helper()
	c.mu.Lock()
	id, ok := c.units[key]
	require.True(t, ok, "key %q is not registered", key)
	c.answers[id] = collect
	var keys []string
	for k, u := range c.units {
		if u == id {
			keys = append(keys, k)
		}
	}
	c.mu.Unlock()
	for _, k := range keys {
		c.onChange(k)
	}
}

func (c *scriptedConsumer) state() (keys []string, collecting map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Sorted(maps.Keys(c.units)), maps.Clone(c.collecting)
}

// frames records the plugins.d frames service discovery writes.
type frames struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (f *frames) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.buf.Write(p)
}

// statuses returns the statuses sent for the pipeline entry, in order.
func (f *frames) statuses() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, line := range strings.Split(f.buf.String(), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 4 && fields[0] == "CONFIG" && strings.HasSuffix(fields[1], ":job") && fields[2] == "status" {
			out = append(out, fields[3])
		}
	}
	return out
}

func newSharedDiscovery(
	t *testing.T,
	factory func(pipeline.Config) (sdPipeline, error),
) (*ServiceDiscovery, chan confFile, chan []*confgroup.Group, *scriptedConsumer, *frames) {
	t.Helper()
	gate, consumer := newSharedGate(t)
	d, configs, output, out, _ := newSharedDiscoveryOn(t, gate.NewRun(), factory)
	return d, configs, output, consumer, out
}

// newSharedGate returns a running ownership gate behind a scripted consumer.
func newSharedGate(t *testing.T) (*ownershipgate.Gate, *scriptedConsumer) {
	t.Helper()
	consumer := newScriptedConsumer()
	gate, err := ownershipgate.NewWithConsumer(ownershipgate.Config{
		PluginName: testPluginName,
	}, consumer)
	require.NoError(t, err)
	consumer.onChange = gate.OnChange
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); gate.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return gate, consumer
}

func newSharedDiscoveryOn(
	t *testing.T,
	run *ownershipgate.Run,
	factory func(pipeline.Config) (sdPipeline, error),
) (*ServiceDiscovery, chan confFile, chan []*confgroup.Group, *frames, context.CancelFunc) {
	t.Helper()
	out := &frames{}
	d, configs, output, cancel := newActorDiscovery(t, Config{
		Ownership:    run,
		DyncfgOutput: dyncfg.NewProtocolOutput(out),
	}, factory)
	return d, configs, output, out, cancel
}

func prepareSharedConfigFile(source, name string) confFile {
	enabled := true
	cfg := pipeline.Config{
		Name:       name,
		Discoverer: mustDiscovererPayload(testDiscovererTypeNetListeners, testNetListenersConfig{}),
		Services:   defaultTestServices(),
		HA: &ownershipunit.Option{
			Enabled: &enabled,
		},
	}
	bs, _ := yaml.Marshal(cfg)
	return confFile{
		source:  source,
		content: bs,
	}
}

// countingPipelines builds pipelines that count their runs and emit one
// discovered job each time they start.
type countingPipelines struct {
	built, runs atomic.Int32
	canceled    chan struct{}
	failOnStop  bool // the runtime panics when it is cancelled, ending as failed
}

func (f *countingPipelines) build(pipeline.Config) (sdPipeline, error) {
	f.built.Add(1)
	return &countingPipeline{f: f}, nil
}

type countingPipeline struct{ f *countingPipelines }

func (p *countingPipeline) Test(context.Context) (bool, error) { return false, nil }
func (p *countingPipeline) Run(ctx context.Context, out chan<- []*confgroup.Group) {
	p.f.runs.Add(1)
	select {
	case out <- []*confgroup.Group{{Source: "discovered", Configs: []confgroup.Config{{"name": "device"}}}}:
	case <-ctx.Done():
	}
	<-ctx.Done()
	if p.f.canceled != nil {
		p.f.canceled <- struct{}{}
	}
	if p.f.failOnStop {
		panic("stopped")
	}
}

const sharedKey = "sd:" + testDiscovererTypeNetListeners + ":job"

func entryStatus(d *ServiceDiscovery) dyncfg.Status { return nameStatus(d, "job") }

func nameStatus(d *ServiceDiscovery, name string) dyncfg.Status {
	entry, ok := d.exposed.LookupByKey(testDiscovererTypeNetListeners + ":" + name)
	if !ok {
		return ""
	}
	return entry.Status
}

func requireStatus(t *testing.T, d *ServiceDiscovery, want dyncfg.Status) {
	t.Helper()
	require.Eventually(t, func() bool { return entryStatus(d) == want }, 5*time.Second, time.Millisecond,
		"want status %s, have %s", want, entryStatus(d))
}

// payloadFunction is a DynCfg command with a net_listeners pipeline payload.
func payloadFunction(d *ServiceDiscovery, t *testing.T, id, command, name string, shared bool) dyncfg.Function {
	ha := ""
	if shared {
		ha = `,"ha":{"enabled":true}`
	}
	payload := `{"name":"` + name + `","discoverer":{"net_listeners":{}},` +
		`"services":[{"id":"test-rule","match":"true"}]` + ha + `}`
	args := []string{id, command}
	if command == "add" {
		args = append(args, name)
	}
	return dyncfg.NewFunction(t.Context(), functions.Function{
		UID:     command,
		Args:    args,
		Source:  "test",
		Payload: []byte(payload),
	})
}

func receiveGroup(t *testing.T, output <-chan []*confgroup.Group) *confgroup.Group {
	t.Helper()
	select {
	case groups := <-output:
		require.Len(t, groups, 1)
		return groups[0]
	case <-time.After(5 * time.Second):
		t.Fatal("no discovered group")
		return nil
	}
}

func TestSharedPipelineFollowsOwnership(t *testing.T) {
	for name, failOnStop := range map[string]bool{
		"runtime completes when stopped": false,
		"runtime fails when stopped":     true,
	} {
		t.Run(name, func(t *testing.T) {
			pipelines := &countingPipelines{
				canceled:   make(chan struct{}, 4),
				failOnStop: failOnStop,
			}
			d, configs, output, consumer, out := newSharedDiscovery(t, pipelines.build)

			configs <- prepareSharedConfigFile("origin", "job")
			requireStatus(t, d, dyncfg.StatusStandby)
			keys, _ := consumer.state()
			assert.Equal(t, []string{sharedKey}, keys)
			assert.Zero(t, pipelines.runs.Load(), "nothing runs before the unit is granted")

			consumer.answer(t, sharedKey, true)
			requireStatus(t, d, dyncfg.StatusRunning)
			assert.Equal(t, "device", receiveGroup(t, output).Configs[0].Name())
			require.Eventually(t, func() bool { _, c := consumer.state(); return c[sharedKey] },
				5*time.Second, time.Millisecond, "a running pipeline reports collecting")

			consumer.answer(t, sharedKey, false)
			removed := receiveGroup(t, output)
			assert.Equal(t, "discovered", removed.Source)
			assert.Empty(t, removed.Configs, "losing the unit removes the discovered jobs")
			waitSignal(t, pipelines.canceled)
			requireStatus(t, d, dyncfg.StatusStandby)
			time.Sleep(50 * time.Millisecond) // a late terminal event of the stopped runtime
			assert.Equal(t, dyncfg.StatusStandby, entryStatus(d))
			assert.Equal(t, []string{"accepted", "standby", "running", "standby"}, out.statuses(),
				"the stopped runtime's terminal event does not reach the entry")
			_, collecting := consumer.state()
			assert.False(t, collecting[sharedKey])
			if failOnStop {
				return // a worker panic quarantines the pipeline's process identity for the run
			}

			consumer.answer(t, sharedKey, true)
			requireStatus(t, d, dyncfg.StatusRunning)
			assert.Equal(t, "device", receiveGroup(t, output).Configs[0].Name())
			assert.Equal(t, int32(2), pipelines.runs.Load())

			applied := applyTestCommand(t, d, actorFunction(d, t.Context(), "job", "disable"))
			require.Equal(t, 200, applied.Result.Code)
			keys, _ = consumer.state()
			assert.Empty(t, keys, "disable releases the unit")
		})
	}
}

func TestSharedPipelineWithoutAnswerStaysOnStandby(t *testing.T) {
	pipelines := &countingPipelines{}
	d, configs, _, _, _ := newSharedDiscovery(t, pipelines.build)
	configs <- prepareSharedConfigFile("origin", "job")
	requireStatus(t, d, dyncfg.StatusStandby)
	time.Sleep(50 * time.Millisecond)
	assert.Zero(t, pipelines.runs.Load())
}

func TestLocalPipelineHoldsNothing(t *testing.T) {
	pipelines := &countingPipelines{}
	d, configs, output, consumer, _ := newSharedDiscovery(t, pipelines.build)
	configs <- prepareConfigFile("origin", "job")
	requireStatus(t, d, dyncfg.StatusRunning)
	receiveGroup(t, output)
	keys, _ := consumer.state()
	assert.Empty(t, keys)
}

func TestStandbyPipelineCommands(t *testing.T) {
	pipelines := &countingPipelines{}
	d, configs, _, consumer, _ := newSharedDiscovery(t, pipelines.build)
	configs <- prepareSharedConfigFile("origin", "job")
	requireStatus(t, d, dyncfg.StatusStandby)
	built := pipelines.built.Load()

	applied := applyTestCommand(t, d, actorFunction(d, t.Context(), "job", "enable"))
	assert.Equal(t, 202, applied.Result.Code)
	require.Len(t, applied.Notifications, 1)
	assert.Equal(t, dyncfg.StatusStandby, applied.Notifications[0].Status)

	// Reading the same configuration again keeps the standby pipeline.
	configs <- prepareSharedConfigFile("origin", "job")
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, dyncfg.StatusStandby, entryStatus(d))
	assert.Equal(t, built, pipelines.built.Load(), "the standby pipeline is not replaced")
	keys, _ := consumer.state()
	assert.Equal(t, []string{sharedKey}, keys)
}

func TestSharedPipelineUnit(t *testing.T) {
	tests := map[string]struct {
		option   any // as decoded from a JSON payload or a converted file
		wantID   string
		wantOK   bool
		wantFail bool
	}{
		"not set":       {},
		"enabled":       {option: map[string]any{"enabled": true}, wantID: "job:go.d:sd.snmp:office", wantOK: true},
		"disabled":      {option: map[string]any{"enabled": false, "name": "office-net"}},
		"manual name":   {option: map[string]any{"name": "office-net"}, wantID: "manual:office-net", wantOK: true},
		"group only":    {option: map[string]any{"group": "g"}, wantFail: true},
		"not a mapping": {option: true, wantFail: true},
		"invalid name":  {option: map[string]any{"name": "Office Net"}, wantFail: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := sdConfig{"name": "office"}
			cfg.SetDiscovererType("snmp")
			if tc.option != nil {
				cfg[ownershipunit.OptionKey] = tc.option
			}
			unit, ok, err := cfg.ownershipUnit("go.d")
			if tc.wantFail {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantID, unit.ID)
		})
	}
}

func TestSharedPipelineWithUnresolvableUnit(t *testing.T) {
	// The unit job:<plugin>:sd.<type>:<name> is longer than a unit identifier may be.
	long := strings.Repeat("n", 250)

	t.Run("file", func(t *testing.T) {
		pipelines := &countingPipelines{}
		d, configs, _, consumer, _ := newSharedDiscovery(t, pipelines.build)
		configs <- prepareSharedConfigFile("origin", long)
		require.Eventually(t, func() bool { return nameStatus(d, long) == dyncfg.StatusFailed },
			5*time.Second, time.Millisecond, "have %s", nameStatus(d, long))
		time.Sleep(50 * time.Millisecond)
		assert.Zero(t, pipelines.built.Load(), "the pipeline is not built")
		assert.Zero(t, pipelines.runs.Load(), "the pipeline does not run unshared")
		keys, _ := consumer.state()
		assert.Empty(t, keys)
	})
	t.Run("dyncfg add", func(t *testing.T) {
		pipelines := &countingPipelines{}
		d, _, _, _, _ := newSharedDiscovery(t, pipelines.build)
		fn := payloadFunction(d, t, d.dyncfgTemplateID(testDiscovererTypeNetListeners), "add", long, true)
		assert.Equal(t, 400, applyTestCommand(t, d, fn).Result.Code)
		assert.Zero(t, pipelines.runs.Load())
	})
	t.Run("dyncfg update", func(t *testing.T) {
		pipelines := &countingPipelines{}
		d, _, _, _, _ := newSharedDiscovery(t, pipelines.build)
		add := payloadFunction(d, t, d.dyncfgTemplateID(testDiscovererTypeNetListeners), "add", long, false)
		require.Equal(t, 202, applyTestCommand(t, d, add).Result.Code)
		update := payloadFunction(d, t, d.dyncfgJobID(testDiscovererTypeNetListeners, long), "update", long, true)
		assert.Equal(t, 400, applyTestCommand(t, d, update).Result.Code)
		assert.Zero(t, pipelines.runs.Load())
	})
	t.Run("dyncfg test", func(t *testing.T) {
		pipelines := &countingPipelines{}
		d, _, _, _, _ := newSharedDiscovery(t, pipelines.build)
		fn := payloadFunction(d, t, d.dyncfgTemplateID(testDiscovererTypeNetListeners), "test", long, true)
		_, err := d.testDyncfgConfig(fn, long)
		resourceErr, ok := errors.AsType[*resourceError](err)
		require.True(t, ok, "have %v", err)
		assert.Equal(t, 400, resourceErr.dyncfgTestCode())
		assert.Zero(t, pipelines.built.Load())
	})
}

func TestSharedPipelineHoldRules(t *testing.T) {
	jobID := func(d *ServiceDiscovery) string { return d.dyncfgJobID(testDiscovererTypeNetListeners, "job") }
	tests := map[string]struct {
		act         func(t *testing.T, d *ServiceDiscovery, configs chan confFile, built *atomic.Int32)
		wantKeys    []string
		wantRemoved []string
	}{
		"removing the file releases the unit": {
			act: func(t *testing.T, _ *ServiceDiscovery, configs chan confFile, _ *atomic.Int32) {
				configs <- confFile{source: "/usr/lib/netdata/conf.d/sd/job.conf"}
			},
			wantRemoved: []string{sharedKey},
		},
		"a file of higher priority keeps the unit": {
			act: func(t *testing.T, d *ServiceDiscovery, configs chan confFile, built *atomic.Int32) {
				before := built.Load()
				configs <- prepareSharedConfigFile("/etc/netdata/go.d/sd/job.conf", "job")
				require.Eventually(t, func() bool { return built.Load() > before }, 5*time.Second, time.Millisecond)
				requireStatus(t, d, dyncfg.StatusStandby)
			},
			wantKeys: []string{sharedKey},
		},
		"an update that stops sharing releases the unit": {
			act: func(t *testing.T, d *ServiceDiscovery, _ chan confFile, _ *atomic.Int32) {
				applied := applyTestCommand(t, d, payloadFunction(d, t, jobID(d), "update", "job", false))
				require.Equal(t, 202, applied.Result.Code)
				requireStatus(t, d, dyncfg.StatusRunning)
			},
			wantRemoved: []string{sharedKey},
		},
		"a DynCfg add over the name releases the unit and holds it again": {
			act: func(t *testing.T, d *ServiceDiscovery, _ chan confFile, _ *atomic.Int32) {
				fn := payloadFunction(d, t, d.dyncfgTemplateID(testDiscovererTypeNetListeners), "add", "job", true)
				applied := applyTestCommand(t, d, fn)
				require.Equal(t, 202, applied.Result.Code)
				applied = applyTestCommand(t, d, actorFunction(d, t.Context(), "job", "enable"))
				require.Equal(t, 202, applied.Result.Code)
				requireStatus(t, d, dyncfg.StatusStandby)
			},
			wantKeys:    []string{sharedKey},
			wantRemoved: []string{sharedKey},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			pipelines := &countingPipelines{}
			d, configs, _, consumer, _ := newSharedDiscovery(t, pipelines.build)
			configs <- prepareSharedConfigFile("/usr/lib/netdata/conf.d/sd/job.conf", "job")
			requireStatus(t, d, dyncfg.StatusStandby)

			tc.act(t, d, configs, &pipelines.built)
			require.Eventually(t, func() bool {
				keys, _ := consumer.state()
				return slices.Equal(keys, tc.wantKeys) && slices.Equal(consumer.removals(), tc.wantRemoved)
			}, 5*time.Second, time.Millisecond)
			time.Sleep(50 * time.Millisecond)
			keys, _ := consumer.state()
			assert.Equal(t, tc.wantKeys, keys)
			assert.Equal(t, tc.wantRemoved, consumer.removals())
		})
	}
}

func TestSharedPipelineAcrossRuns(t *testing.T) {
	gate, consumer := newSharedGate(t)
	first := &countingPipelines{}
	d, configs, _, _, cancel := newSharedDiscoveryOn(t, gate.NewRun(), first.build)
	configs <- prepareSharedConfigFile("origin", "job")
	requireStatus(t, d, dyncfg.StatusStandby)

	cancel()
	require.Eventually(t, func() bool {
		d.mgr.mux.Lock()
		defer d.mgr.mux.Unlock()
		return len(d.mgr.pipelines) == 0
	}, 5*time.Second, time.Millisecond)
	keys, _ := consumer.state()
	assert.Equal(t, []string{sharedKey}, keys, "run shutdown keeps the unit for the next run")
	assert.Empty(t, consumer.removals())

	// The next run reads the configuration without the option: the carried unit
	// is released at once, not at the end of the dormant grace.
	second := &countingPipelines{}
	d, configs, _, _, _ = newSharedDiscoveryOn(t, gate.NewRun(), second.build)
	configs <- prepareConfigFile("origin", "job")
	requireStatus(t, d, dyncfg.StatusRunning)
	keys, _ = consumer.state()
	assert.Empty(t, keys)
	assert.Equal(t, []string{sharedKey}, consumer.removals())
}
