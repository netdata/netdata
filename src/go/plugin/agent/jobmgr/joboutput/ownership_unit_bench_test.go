// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"context"
	"testing"

	secretresolver "github.com/netdata/netdata/go/plugins/plugin/agent/secrets/resolver"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/stretchr/testify/require"
)

// BenchmarkFactoryValidateConfigUnshared measures validation of a job that is
// not shared for high availability. Compare allocations against the base
// commit with benchstat; ns/op is a development-machine trend only. The
// zero-allocation fast path is asserted by
// TestFactoryResolveOwnershipUnitUnsharedDoesNotAllocate.
func BenchmarkFactoryValidateConfigUnshared(b *testing.B) {
	resolver, err := secretresolver.NewAtomicResolver(nil)
	require.NoError(b, err)
	modules := collectorapi.Registry{
		"module": {CreateV2: func() collectorapi.CollectorV2 { return &factoryTestV2{state: &factoryTestState{}} }},
	}
	configModules, err := NewConfigModuleFactory(ConfigModuleFactoryConfig{
		Modules: modules,
		Configs: testConfigResolver(b, resolver, unavailableStoreScope),
	})
	require.NoError(b, err)
	factory := &Factory{config: FactoryConfig{Modules: modules, ConfigModules: configModules}}
	config := factoryTestConfig(false)

	b.ReportAllocs()
	for b.Loop() {
		if err := factory.ValidateConfig(context.Background(), config); err != nil {
			require.FailNow(b, "benchmark failed", err)
		}
	}
}
