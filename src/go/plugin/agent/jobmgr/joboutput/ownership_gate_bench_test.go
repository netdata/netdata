// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"context"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/containment"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	secretresolver "github.com/netdata/netdata/go/plugins/plugin/agent/secrets/resolver"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/hostoutput"
	"github.com/stretchr/testify/require"
)

// BenchmarkFactoryCandidateUnshared measures the staged construction of a job
// that is not shared for high availability: a successful build, probe and
// release, with a high availability gate configured. The gate is never
// consulted. Compare allocations against the base commit with benchstat:
// build the base test binary with go test -c -overlay, keeping this file and
// mapping ownership_gate_bench_hook_test.go to a stub without a gate, so both
// sides run this same workload. ns/op is a development-machine trend only.
func BenchmarkFactoryCandidateUnshared(b *testing.B) {
	creator := collectorapi.Creator{
		CreateV2: func() collectorapi.CollectorV2 {
			return &factoryTestV2{
				state:    &factoryTestState{},
				store:    metrix.NewCollectorStore(),
				template: factoryTestChartTemplate,
			}
		},
	}
	modules := collectorapi.Registry{
		"module": creator,
	}
	frames, err := lifecycle.NewFrameOwner(&factoryTestOutput{})
	require.NoError(b, err)
	cleanupOutput, err := NewCleanupOutputGate(frames)
	require.NoError(b, err)
	resolver, err := secretresolver.NewAtomicResolver(nil)
	require.NoError(b, err)
	configModules, err := NewConfigModuleFactory(ConfigModuleFactoryConfig{
		Modules: modules,
		Configs: testConfigResolver(b, resolver, unavailableStoreScope),
	})
	require.NoError(b, err)
	attempts, err := containment.NewAuthority(nil)
	require.NoError(b, err)
	b.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(b, attempts.Shutdown(ctx))
	})
	config := FactoryConfig{
		PluginName:    "test",
		Epoch:         1,
		Attempts:      attempts,
		Modules:       modules,
		Frames:        frames,
		CleanupOutput: cleanupOutput,
		ConfigModules: configModules,
		Publication:   hostoutput.New(),
		Scheduler:     newTestScheduler(b),
	}
	gateCalls := benchOwnershipGate(&config)
	factory, err := NewFactory(config)
	require.NoError(b, err)
	jobConfig := factoryTestConfig(false)

	b.ReportAllocs()
	for b.Loop() {
		stage, err := factory.newCandidate(jobConfig)
		if err != nil {
			require.FailNow(b, "benchmark failed", err)
		}
		stage.Start()
		<-stage.Ready()
		result, err := stage.inspect()
		if err != nil || result.err != nil || result.failure != nil {
			require.FailNow(b, "candidate build failed", "%v %v %v", err, result.err, result.failure)
		}
		stage.Release()
	}
	b.StopTimer()
	require.Zero(b, gateCalls(), "an unshared job does not consult the gate")
}
