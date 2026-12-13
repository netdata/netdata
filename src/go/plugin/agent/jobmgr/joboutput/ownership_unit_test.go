// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"context"
	"errors"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	secretresolver "github.com/netdata/netdata/go/plugins/plugin/agent/secrets/resolver"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const ownershipTestGUID = "3f2504e0-4f89-11d3-9a0c-0305e82c3301"

// ownershipTestV2 is a collector that declares its target from its address,
// whose default is the module's Address.
type ownershipTestV2 struct {
	factoryTestV2 `yaml:",inline"`
	Address       string           `yaml:"address"`
	Timeout       confopt.Duration `yaml:"timeout"`
	declareErr    error
	declarePanic  bool
	cleanupPanic  bool
	declaredOn    *ownershipTestV2
}

func (c *ownershipTestV2) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	c.declaredOn = c
	if c.declarePanic {
		panic("declaration panic")
	}
	if c.declareErr != nil {
		return ownershipunit.TargetIdentity{}, c.declareErr
	}
	target := struct {
		Address string `yaml:"address"`
	}{Address: c.Address}
	if err := decode(&target); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	if target.Address == "" {
		return ownershipunit.TargetIdentity{}, nil
	}
	return ownershipunit.TargetIdentity{
		Input: map[string]string{"address": target.Address},
	}, nil
}

func (c *ownershipTestV2) Cleanup(ctx context.Context) {
	if c.cleanupPanic {
		panic("cleanup panic with secret-value")
	}
	c.factoryTestV2.Cleanup(ctx)
}

type ownershipTestModules struct {
	created     int
	createPanic bool
	modify      func(*ownershipTestV2)
	last        *ownershipTestV2
}

func (m *ownershipTestModules) creator(declares bool) collectorapi.Creator {
	return collectorapi.Creator{
		CreateV2: func() collectorapi.CollectorV2 {
			m.created++
			if m.createPanic {
				panic("create panic with secret-value")
			}
			base := factoryTestV2{
				state:    &factoryTestState{},
				store:    metrix.NewCollectorStore(),
				template: factoryTestChartTemplate,
			}
			if !declares {
				return &base
			}
			module := &ownershipTestV2{
				factoryTestV2: base,
			}
			if m.modify != nil {
				m.modify(module)
			}
			m.last = module
			return module
		},
	}
}

func ownershipTestConfig(extra map[string]any) confgroup.Config {
	config := factoryTestConfig(false)
	for key, value := range extra {
		config[key] = value
	}
	return config
}

func sharedVnode(option *ownershipunit.Option) jobruntime.VnodeSnapshot {
	return jobruntime.VnodeSnapshot{
		Vnode: &vnodes.VirtualNode{
			GUID:     ownershipTestGUID,
			Hostname: "router",
		},
		HA: option,
	}
}

func TestFactoryResolveOwnershipUnit(t *testing.T) {
	address := "${env:ROUTER_ADDRESS}:161"
	targetHash, err := ownershipunit.TargetHash(map[string]string{"address": address})
	require.NoError(t, err)
	label := ownershipunit.Label{
		Plugin: "test",
		Module: "module",
		Job:    "job",
	}

	tests := map[string]struct {
		declares bool
		config   map[string]any
		vnode    jobruntime.VnodeSnapshot
		want     *ownershipunit.Unit
		probes   int
		wantErr  string
	}{
		"not shared": {
			declares: true,
			config:   map[string]any{"address": address},
		},
		"explicitly not shared": {
			declares: true,
			config:   map[string]any{"address": address, "ha": map[any]any{"enabled": false}},
		},
		"declared target, reference hashed as written": {
			declares: true,
			config:   map[string]any{"address": address, "ha": map[any]any{"enabled": true, "group": "dc1"}},
			want: &ownershipunit.Unit{
				ID:    "target:test:module:" + targetHash,
				Group: "dc1",
				Label: label,
			},
			probes: 1,
		},
		"collector without the capability": {
			config: map[string]any{"ha": map[string]any{"enabled": true}},
			want: &ownershipunit.Unit{
				ID:    "job:test:module:job",
				Label: label,
			},
			probes: 1,
		},
		"manual name probes only for the node": {
			declares: true,
			config:   map[string]any{"address": address, "ha": map[any]any{"name": "core-router"}},
			want: &ownershipunit.Unit{
				ID:    "manual:core-router",
				Label: label,
			},
			probes: 1,
		},
		"shared vnode needs no probe": {
			declares: true,
			config:   map[string]any{"address": address, "vnode": "router"},
			vnode: sharedVnode(&ownershipunit.Option{
				Enabled: new(true),
			}),
			want: &ownershipunit.Unit{
				ID:    "node:" + ownershipTestGUID,
				Node:  ownershipTestGUID,
				Label: label,
			},
		},
		"unshared vnode": {
			declares: true,
			config:   map[string]any{"address": address, "vnode": "router"},
			vnode:    sharedVnode(nil),
		},
		"job option on a vnode job": {
			declares: true,
			config:   map[string]any{"vnode": "router", "ha": map[any]any{"enabled": true}},
			vnode:    sharedVnode(nil),
			wantErr:  `the job reports into a vnode; set ha on the vnode definition instead`,
		},
		"scalar option": {
			config:  map[string]any{"ha": true},
			wantErr: "ha must be a mapping",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			modules := &ownershipTestModules{}
			factory, _ := newFactoryTestHarness(t, modules.creator(test.declares), nil)

			got, err := factory.resolveOwnershipUnit(context.Background(), ownershipTestConfig(test.config), test.vnode)

			assert.Equal(t, test.probes, modules.created)
			if test.wantErr != "" {
				require.Error(t, err)
				requireInvalidConfiguration(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// Agents with the same configuration resolve the same unit, whatever source
// or provider delivered the job.
func TestFactoryOwnershipUnitIsEqualAcrossAgents(t *testing.T) {
	resolve := func(source, provider string) ownershipunit.Unit {
		modules := &ownershipTestModules{}
		factory, _ := newFactoryTestHarness(t, modules.creator(true), nil)
		config := ownershipTestConfig(map[string]any{
			"address": "192.0.2.10:161",
			"ha":      map[any]any{"enabled": true},
		}).SetSource(source).SetProvider(provider)

		unit, err := factory.resolveOwnershipUnit(context.Background(), config, jobruntime.VnodeSnapshot{})
		require.NoError(t, err)
		require.NotNil(t, unit)
		return *unit
	}

	assert.Equal(t, resolve("file=/etc/netdata/go.d/module.conf", "file reader"), resolve("dyncfg", "dyncfg"))
}

func TestFactoryOwnershipUnitDeclarationFailures(t *testing.T) {
	tests := map[string]struct {
		modify      func(*ownershipTestV2)
		createPanic bool
		address     any
		wantErr     string
	}{
		"private error": {
			modify:  func(m *ownershipTestV2) { m.declareErr = errors.New("cannot parse secret-value") },
			wantErr: "the collector cannot identify its target from the configuration",
		},
		"public error": {
			modify: func(m *ownershipTestV2) {
				m.declareErr = dyncfg.NewPublicError("the address has no port", errors.New("cause"))
			},
			wantErr: "the address has no port",
		},
		"panic": {
			modify:  func(m *ownershipTestV2) { m.declarePanic = true },
			wantErr: "the collector panicked declaring its target",
		},
		"identifying field does not decode": {
			address: []any{"secret-value"},
			wantErr: "the configuration does not decode into the collector's target fields",
		},
		"creation panic": {
			createPanic: true,
			wantErr:     "the collector cannot be created",
		},
		"cleanup panic": {
			modify:  func(m *ownershipTestV2) { m.cleanupPanic = true },
			wantErr: "the collector failed to clean up",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			modules := &ownershipTestModules{
				modify:      test.modify,
				createPanic: test.createPanic,
			}
			factory, _ := newFactoryTestHarness(t, modules.creator(true), nil)
			config := ownershipTestConfig(map[string]any{"ha": map[any]any{"enabled": true}})
			if test.address != nil {
				config["address"] = test.address
			}

			_, err := factory.resolveOwnershipUnit(context.Background(), config, jobruntime.VnodeSnapshot{})

			require.Error(t, err)
			requireInvalidConfiguration(t, err, test.wantErr)
			assert.NotContains(t, err.Error(), "secret-value")
		})
	}
}

// A target local to each Agent fails a shared job with a message that says
// how to share it, and a job that names its unit is shared anyway.
func TestFactoryOwnershipUnitLocalTarget(t *testing.T) {
	resolve := func(option map[any]any) (*ownershipunit.Unit, error) {
		modules := &ownershipTestModules{
			modify: func(m *ownershipTestV2) { m.declareErr = ownershipunit.ErrLocalTarget },
		}
		factory, _ := newFactoryTestHarness(t, modules.creator(true), nil)
		config := ownershipTestConfig(map[string]any{"ha": option})
		return factory.resolveOwnershipUnit(context.Background(), config, jobruntime.VnodeSnapshot{})
	}

	_, err := resolve(map[any]any{"enabled": true})
	require.Error(t, err)
	requireInvalidConfiguration(t, err, ownershipunit.ErrLocalTarget.Error())

	unit, err := resolve(map[any]any{"name": "local-app"})
	require.NoError(t, err)
	require.NotNil(t, unit)
	assert.Equal(t, "manual:local-app", unit.ID)
}

func TestFactoryValidateConfigChecksOwnershipOption(t *testing.T) {
	tests := map[string]struct {
		config  map[string]any
		wantErr string
	}{
		"not set":         {},
		"valid":           {config: map[string]any{"ha": map[any]any{"enabled": true, "group": "dc1"}}},
		"vnode job":       {config: map[string]any{"vnode": "router"}},
		"unknown key":     {config: map[string]any{"ha": map[any]any{"unit": "x"}}, wantErr: `ha: unknown key (accepted: enabled, name, group)`},
		"invalid name":    {config: map[string]any{"ha": map[any]any{"name": "Router"}}, wantErr: "ha.name must be"},
		"job on a vnode":  {config: map[string]any{"vnode": "router", "ha": map[any]any{"enabled": false}}, wantErr: "set ha on the vnode definition"},
		"empty mapping":   {config: map[string]any{"ha": map[any]any{}}, wantErr: "ha must set enabled or name"},
		"scalar":          {config: map[string]any{"ha": "yes"}, wantErr: "ha must be a mapping"},
		"group only":      {config: map[string]any{"ha": map[any]any{"group": "dc1"}}, wantErr: "ha must set enabled or name"},
		"invalid group":   {config: map[string]any{"ha": map[any]any{"enabled": true, "group": "DC1"}}, wantErr: "ha.group"},
		"name and enable": {config: map[string]any{"ha": map[any]any{"enabled": true, "name": "r1"}}},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			modules := &ownershipTestModules{}
			factory, _ := newFactoryTestHarness(t, modules.creator(true), nil)

			err := factory.ValidateConfig(context.Background(), ownershipTestConfig(test.config))

			if test.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			requireInvalidConfiguration(t, err, test.wantErr)
		})
	}
}

// A constructed job carries its unit through candidate preparation and
// attachment.
func TestFactoryConstructedJobCarriesOwnershipUnit(t *testing.T) {
	tests := map[string]struct {
		config   map[string]any
		wantUnit bool
	}{
		"shared":     {config: map[string]any{"address": "192.0.2.10:161", "ha": map[any]any{"enabled": true}}, wantUnit: true},
		"not shared": {config: map[string]any{"address": "192.0.2.10:161"}},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			modules := &ownershipTestModules{}
			factory, _ := newFactoryTestHarness(t, modules.creator(true), nil)
			permit, tasks := issueTestJobPermit(t, "module_job", 1)

			prepared, failure, err := prepareFactoryTestCandidate(
				context.Background(),
				factory,
				ownershipTestConfig(test.config),
				lifecycle.ResourceIdentity{
					ID:         "module_job",
					Generation: 1,
				},
				permit,
			)
			require.NoError(t, err)
			require.Nil(t, failure)

			unit, ok := prepared.state.constructed.OwnershipUnit()
			assert.Equal(t, test.wantUnit, ok)
			if test.wantUnit {
				assert.Equal(t, ownershipunit.Label{
					Plugin: "test",
					Module: "module",
					Job:    "job",
				}, unit.Label)
				assert.Regexp(t, `^target:test:module:[0-9a-f]{32}$`, unit.ID)
			}

			resource, err := prepared.AcceptStart(context.Background(), 1)
			require.NoError(t, err)
			generation := resource.(*JobGeneration)
			attached, ok := generation.resources.OwnershipUnit()
			assert.Equal(t, test.wantUnit, ok)
			assert.Equal(t, unit, attached)

			require.NoError(t, generation.AwaitReady(t.Context()))
			require.NoError(t, generation.Stop(context.Background()))
			require.NoError(t, generation.Finalize())
			requireFactoryAttemptsIdle(t, factory)
			require.EqualValues(t, lifecycle.LongLivedCensus{}, tasks.LongLivedCensus())
		})
	}
}

func requireInvalidConfiguration(t *testing.T, err error, message string) {
	t.Helper()
	public, ok := dyncfg.PublicMessage(err)
	require.True(t, ok, "error is not public: %v", err)
	assert.Contains(t, public, message)
	failure := jobConfigFailure(err, "construction")
	assert.Equal(t, "configuration", failure.Stage)
	assert.Equal(t, "invalid_configuration", failure.Reason)
	var invalid *invalidJobConfigurationError
	assert.ErrorAs(t, err, &invalid)
}

// A secret reference is part of the identity as written: the target identity
// path never resolves it, so the identity is equal on every Agent whatever the
// secret holds there.
func TestConfigModuleFactoryTargetIdentityDoesNotResolveReferences(t *testing.T) {
	modules := &ownershipTestModules{}
	failingScope := func([]string) (secretresolver.AtomicScope, error) {
		t.Error("the target identity path resolved a secret reference")
		return nil, errors.New("unexpected resolution")
	}
	configModules, err := NewConfigModuleFactory(ConfigModuleFactoryConfig{
		Modules: collectorapi.Registry{
			"module": modules.creator(true),
		},
		Configs: testConfigResolver(t, testAtomicResolver(t), failingScope),
	})
	require.NoError(t, err)
	const reference = "${store:vault:routers:core}:161"
	config := ownershipTestConfig(map[string]any{"address": reference, "ha": map[any]any{"enabled": true}})

	identity, err := configModules.TargetIdentity(context.Background(), config)

	require.NoError(t, err)
	assert.Equal(t, ownershipunit.TargetIdentity{
		Input: map[string]string{"address": reference},
	}, identity)
	assert.Equal(t, 1, modules.created)
}

// A job that is not shared takes the fast path: no allocation and no
// collector instance.
func TestFactoryResolveOwnershipUnitUnsharedDoesNotAllocate(t *testing.T) {
	modules := &ownershipTestModules{}
	factory, _ := newFactoryTestHarness(t, modules.creator(true), nil)
	config := ownershipTestConfig(map[string]any{"address": "192.0.2.10:161"})
	ctx := context.Background()

	allocs := testing.AllocsPerRun(100, func() {
		unit, err := factory.resolveOwnershipUnit(ctx, config, jobruntime.VnodeSnapshot{})
		if unit != nil || err != nil {
			t.Fatal("unexpected unit")
		}
	})

	assert.Zero(t, allocs)
	assert.Zero(t, modules.created)
}

// A secret reference in a field that does not identify the target, here a
// typed duration that only decodes once resolved, does not prevent sharing:
// the job is valid when not shared, so it is valid when shared.
func TestConfigModuleFactoryTargetIdentityIgnoresUnresolvedTypedFields(t *testing.T) {
	modules := &ownershipTestModules{}
	unavailableScope := func([]string) (secretresolver.AtomicScope, error) {
		return nil, errors.New("store unavailable")
	}
	configModules, err := NewConfigModuleFactory(ConfigModuleFactoryConfig{
		Modules: collectorapi.Registry{
			"module": modules.creator(true),
		},
		Configs: testConfigResolver(t, testAtomicResolver(t), unavailableScope),
	})
	require.NoError(t, err)
	config := ownershipTestConfig(map[string]any{
		"address": "192.0.2.10:161",
		"timeout": "${store:vault:collectors:timeout}",
		"ha":      map[any]any{"enabled": true},
	})
	ctx := context.Background()

	require.NoError(t, configModules.Validate(ctx, config))
	identity, err := configModules.TargetIdentity(ctx, config)

	require.NoError(t, err)
	assert.Equal(t, ownershipunit.TargetIdentity{
		Input: map[string]string{"address": "192.0.2.10:161"},
	}, identity)
}

// The declaration runs on a fresh module that holds only the collector's
// defaults: an omitted identifying field and the same value written out give
// one identifier, and nothing else of the configuration is applied.
func TestConfigModuleFactoryTargetIdentityUsesDefaults(t *testing.T) {
	modules := &ownershipTestModules{
		modify: func(m *ownershipTestV2) { m.Address = "192.0.2.10:161" },
	}
	factory, _ := newFactoryTestHarness(t, modules.creator(true), nil)
	resolve := func(extra map[string]any) ownershipunit.Unit {
		t.Helper()
		extra["ha"] = map[any]any{"enabled": true}
		unit, err := factory.resolveOwnershipUnit(context.Background(), ownershipTestConfig(extra), jobruntime.VnodeSnapshot{})
		require.NoError(t, err)
		require.NotNil(t, unit)
		return *unit
	}

	omitted := resolve(map[string]any{"option_str": "configured"})
	require.NotNil(t, modules.last.declaredOn)
	assert.Empty(t, modules.last.OptionStr, "the declaration ran on a configured module")

	assert.Equal(t, omitted, resolve(map[string]any{"address": "192.0.2.10:161"}))
	assert.NotEqual(t, omitted, resolve(map[string]any{"address": "192.0.2.11:161"}))
}
