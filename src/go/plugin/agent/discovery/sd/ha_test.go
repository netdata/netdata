// SPDX-License-Identifier: GPL-3.0-or-later

package sd

import (
	"bytes"
	"context"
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
	consumer := newScriptedConsumer()
	gate, err := ownershipgate.NewWithConsumer(ownershipgate.Config{
		PluginName: testPluginName,
	}, consumer)
	require.NoError(t, err)
	consumer.onChange = gate.OnChange
	run := gate.NewRun()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); gate.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	out := &frames{}
	d, configs, output, _ := newActorDiscovery(t, Config{
		Ownership:    run,
		DyncfgOutput: dyncfg.NewProtocolOutput(out),
	}, factory)
	return d, configs, output, consumer, out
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

func entryStatus(d *ServiceDiscovery) dyncfg.Status {
	entry, ok := d.exposed.LookupByKey(testDiscovererTypeNetListeners + ":job")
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
