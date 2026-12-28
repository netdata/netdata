// SPDX-License-Identifier: GPL-3.0-or-later

package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/safewriter"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/dummy"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/composition"
	"github.com/netdata/netdata/go/plugins/plugin/agent/policy"
	secretconfig "github.com/netdata/netdata/go/plugins/plugin/agent/secrets"
	secretresolver "github.com/netdata/netdata/go/plugins/plugin/agent/secrets/resolver"
	"github.com/netdata/netdata/go/plugins/plugin/agent/secrets/secretstore"
	"github.com/netdata/netdata/go/plugins/plugin/agent/secrets/secretstore/backends"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNew(t *testing.T) {
	t.Run("uses injected module registry", func(t *testing.T) {
		reg := prepareRegistry(&sync.Mutex{}, map[string]int{}, "module1")
		a := New(Config{Name: "test", ModuleRegistry: reg})
		assert.Equal(t, reg, a.ModuleRegistry)
	})

	t.Run("keeps nil module registry when not provided", func(t *testing.T) {
		a := New(Config{Name: "test"})
		assert.Nil(t, a.ModuleRegistry)
	})
}

func TestNormalizeProcessControlErrorChecksEveryLeaf(t *testing.T) {
	unexpected := errors.New("unexpected")
	stopped := composition.ErrProcessStopped
	restart := errors.Join(ErrProcessRestartRequired)
	// QUIT interrupts an accepted restart. Only the restart result carries the stopped marker.
	quit := errors.Join(stopped, ErrProcessRestartRequired)
	failed := errors.Join(stopped, unexpected)
	quitFailed := errors.Join(stopped, errors.Join(ErrProcessRestartRequired, unexpected))
	for name, test := range map[string]struct {
		err  error
		want error
	}{
		"stopped":                     {err: stopped, want: ErrNotRunning},
		"stopped with failure":        {err: failed, want: failed},
		"uninterrupted restart":       {err: restart, want: restart},
		"QUIT during restart":         {err: quit, want: ErrProcessRestartRequired},
		"QUIT with finalizer failure": {err: quitFailed, want: quitFailed},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, test.want, normalizeProcessControlError(test.err))
		})
	}
}

func TestAgent_serviceDiscoveryEnabled(t *testing.T) {
	tests := map[string]struct {
		agent *Agent
		want  bool
	}{
		"non-terminal policy enables service discovery": {
			agent: &Agent{runModePolicy: policy.Agent(false)},
			want:  true,
		},
		"terminal policy disables service discovery": {
			agent: &Agent{runModePolicy: policy.Agent(true)},
			want:  false,
		},
		"plugin-level disable wins over policy": {
			agent: &Agent{
				runModePolicy:           policy.Agent(false),
				DisableServiceDiscovery: true,
			},
			want: false,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			require.NotNil(t, test.agent)
			assert.Equal(t, test.want, test.agent.serviceDiscoveryEnabled())
		})
	}
}

func TestAgent_setupRuntimeService(t *testing.T) {
	tests := map[string]struct {
		policy      policy.RunModePolicy
		wantEnabled bool
	}{
		"terminal mode disables runtime service": {
			policy:      policy.Agent(true),
			wantEnabled: false,
		},
		"non-terminal mode enables runtime service": {
			policy:      policy.Agent(false),
			wantEnabled: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			a := New(Config{
				Name:          "test",
				RunModePolicy: test.policy,
			})
			require.NotNil(t, a)
			a.Out = io.Discard

			svc := a.setupRuntimeService()
			if !test.wantEnabled {
				assert.Nil(t, svc)
				return
			}

			require.NotNil(t, svc)
		})
	}
}

func TestAgent_Run(t *testing.T) {
	tests := map[string]struct {
		restarts int
		secrets  bool
	}{
		"collects and terminates with secrets":    {secrets: true},
		"collects and terminates without secrets": {},
		"restart without secrets":                 {restarts: 1},
		"acknowledged restart rotates the complete generation": {
			restarts: 1,
			secrets:  true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			a := newLifecycleTestAgent()
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, "ss"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(root, "ss", "vault.conf"), []byte("jobs:\n  - name: sentinel\n    kind: vault\n"), 0600))
			a.CollectorsConfDir = []string{root}
			loads := 0
			a.loadSecretStores = func(roots []string) ([]secretstore.Config, []error) {
				loads++
				return secretstore.LoadFileConfigs(roots)
			}
			if test.secrets {
				resolver, err := secretresolver.NewDefaultAtomicResolver()
				require.NoError(t, err)
				creators, err := secretstore.NewCreatorCatalog(backends.Creators())
				require.NoError(t, err)
				a.Secrets = &secretconfig.Config{Resolver: resolver, Creators: creators}
			}
			var buf bytes.Buffer
			a.Out = safewriter.New(&buf)
			reader, writer := io.Pipe()
			a.In = reader

			var mux sync.Mutex
			stats := make(map[string]int)
			a.ModuleRegistry = prepareRegistry(&mux, stats, "module1", "module2")

			runDone := make(chan error, 1)
			go func() { runDone <- a.run(context.Background()) }()
			waitForCollection(t, &mux, stats, 1)

			for restart := 0; restart < test.restarts; restart++ {
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				require.NoError(t, a.Restart(ctx))
				cancel()
				waitForCollection(t, &mux, stats, restart+2)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			require.NoError(t, a.Terminate(ctx))
			cancel()
			require.NoError(t, writer.Close())
			require.NoError(t, <-runDone)
			assert.ErrorIs(t, a.Restart(context.Background()), ErrNotRunning)
			assert.ErrorIs(t, a.Terminate(context.Background()), ErrNotRunning)

			generations := test.restarts + 1
			for _, module := range []string{"module1", "module2"} {
				assert.Equalf(t, generations, stats[module+"_init"], "%s init", module)
				assert.Equalf(t, generations, stats[module+"_check"], "%s check", module)
				assert.Equalf(t, generations, stats[module+"_charts"], "%s charts", module)
				assert.Equalf(
					t,
					generations,
					stats[module+"_collect"],
					"%s collect",
					module,
				)
				assert.Equalf(t, generations, stats[module+"_cleanup"], "%s cleanup", module)
			}
			assert.NotEmpty(t, buf.String())
			if test.secrets {
				require.Equal(t, 1, loads, "file configurations are process-fixed")
				require.Contains(t, buf.String(), "test:secretstore:vault")
			} else {
				require.Zero(t, loads)
				require.NotContains(t, buf.String(), "test:secretstore:")
			}
		})
	}
}

func newLifecycleTestAgent() *Agent {
	return New(Config{
		Name: "test",
		RunModePolicy: policy.RunModePolicy{
			IsTerminal:           false,
			AutoEnableDiscovered: true,
			EnableRuntimeCharts:  true,
		},
		DiscoveryProviders: []discovery.ProviderFactory{
			discovery.NewProviderFactory(
				"dummy",
				func(ctx discovery.BuildContext) (discovery.Discoverer, bool, error) {
					if len(ctx.DummyNames) == 0 {
						return nil, false, nil
					}
					d, err := dummy.NewDiscovery(dummy.Config{
						Registry: ctx.Registry,
						Names:    ctx.DummyNames,
					})
					if err != nil {
						return nil, false, err
					}
					return d, true, nil
				},
			),
		},
	})
}

func waitForCollection(
	t *testing.T,
	mux *sync.Mutex,
	stats map[string]int,
	generations int,
) {
	t.Helper()
	require.Eventually(t, func() bool {
		mux.Lock()
		defer mux.Unlock()
		return stats["module1_collect"] >= generations &&
			stats["module2_collect"] >= generations
	}, 4*time.Second, 50*time.Millisecond)
}

func prepareRegistry(mux *sync.Mutex, stats map[string]int, names ...string) collectorapi.Registry {
	reg := collectorapi.Registry{}
	for _, name := range names {
		reg.Register(name, collectorapi.Creator{
			Create: func() collectorapi.CollectorV1 {
				return prepareMockModule(name, mux, stats)
			},
		})
	}
	return reg
}

func prepareMockModule(name string, mux *sync.Mutex, stats map[string]int) collectorapi.CollectorV1 {
	var firstCollection sync.Once
	return &collectorapi.MockCollectorV1{
		InitFunc: func(context.Context) error {
			mux.Lock()
			defer mux.Unlock()
			stats[name+"_init"]++
			return nil
		},
		CheckFunc: func(context.Context) error {
			mux.Lock()
			defer mux.Unlock()
			stats[name+"_check"]++
			return nil
		},
		ChartsFunc: func() *collectorapi.Charts {
			mux.Lock()
			defer mux.Unlock()
			stats[name+"_charts"]++
			return &collectorapi.Charts{
				&collectorapi.Chart{ID: "id", Title: "title", Units: "units", Dims: collectorapi.Dims{{ID: "id1"}}},
			}
		},
		CollectFunc: func(context.Context) map[string]int64 {
			firstCollection.Do(func() {
				mux.Lock()
				defer mux.Unlock()
				stats[name+"_collect"]++
			})
			return map[string]int64{"id1": 1}
		},
		CleanupFunc: func(context.Context) {
			mux.Lock()
			defer mux.Unlock()
			stats[name+"_cleanup"]++
		},
	}
}
