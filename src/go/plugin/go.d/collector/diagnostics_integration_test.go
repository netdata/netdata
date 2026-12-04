// SPDX-License-Identifier: GPL-3.0-or-later

package collector

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	agentdiscovery "github.com/netdata/netdata/go/plugins/plugin/agent/discovery"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/composition"
	secretconfig "github.com/netdata/netdata/go/plugins/plugin/agent/secrets"
	secretresolver "github.com/netdata/netdata/go/plugins/plugin/agent/secrets/resolver"
	"github.com/netdata/netdata/go/plugins/plugin/agent/secrets/secretstore"
	"github.com/netdata/netdata/go/plugins/plugin/agent/secrets/secretstore/backends"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	snmpdiag "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp/diagnostics"
	snmptopology "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_topology"
	"github.com/stretchr/testify/require"
)

func TestNormalSNMPFailedReadinessPublishesWithoutTopology(t *testing.T) {
	tests := map[string]struct {
		phase, outcome, reason, stage string
		config                        confgroup.Config
	}{
		"collector init": {phase: "init",
			outcome: "failed",
			reason:  "missing_hostname",
			stage:   "autodetection"},
		"before construction": {
			phase:   "unknown",
			outcome: "unknown",
			stage:   "vnode",
			config: confgroup.Config{
				"module":       "snmp",
				"name":         "missing-vnode-device",
				"hostname":     "192.0.2.10",
				"vnode":        "missing-vnode",
				"update_every": 10,
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			document := runNormalSNMPFailurePublication(t, tc.config)
			row := document.Snapshot.Lifecycle.Cut.Entries[0]
			require.Equal(t, tc.phase, row.LastCompleted.Phase)
			require.Equal(t, tc.outcome, row.LastCompleted.Outcome)
			require.Equal(t, tc.reason, row.LastCompleted.Failure.Reason)
			require.Equal(t, tc.stage, row.LastCompleted.PreparationFailure.Stage)
			require.Equal(t, "not_attempted", row.Profiles.State)
		})
	}
}

func runNormalSNMPFailurePublication(t *testing.T, config confgroup.Config) snmpdiag.Document {
	t.Helper()
	dir := t.TempDir()
	registry, services := NewRegistry(dir)
	publisher := services.SNMPPublisher
	// Exercise the real normal-SNMP Creator and failed Init commit with the
	// topology module entirely absent from enabled modules.
	modules := collectorapi.Registry{
		"snmp": registry["snmp"],
	}
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	resolver, err := secretresolver.NewDefaultAtomicResolver()
	require.NoError(t, err)
	creators, err := secretstore.NewCreatorCatalog(backends.Creators())
	require.NoError(t, err)
	process, err := composition.NewProcess(composition.Config{
		Secrets:    &composition.SecretsConfig{Providers: secretconfig.Config{Resolver: resolver, Creators: creators}},
		Input:      reader,
		Output:     io.Discard,
		PluginName: "go.d",
		Modules:    modules,
		Defaults: confgroup.Registry{
			"snmp": {},
		},
		AutoEnable:      true,
		ShutdownTimeout: time.Second,
		Services:        []composition.ProcessService{publisher},
		DiscoveryProviders: []agentdiscovery.ProviderFactory{
			agentdiscovery.NewProviderFactory(
				"test",
				func(agentdiscovery.BuildContext) (agentdiscovery.Discoverer, bool, error) {
					return diagnosticTestDiscovery{config: config}, true, nil
				},
			),
		},
	})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- process.Run(ctx) }()
	var document snmpdiag.Document
	require.Eventually(t, func() bool {
		file, err := os.Open(filepath.Join(snmpdiag.DirectoryPath(dir), snmpdiag.LifecycleFilename))
		if err != nil {
			return false
		}
		defer file.Close()
		document, err = snmpdiag.Read(file, snmpdiag.DefaultReadLimits())
		return err == nil && len(document.Snapshot.Lifecycle.Cut.Entries) == 1
	}, 3*time.Second, 5*time.Millisecond)
	require.Nil(t, document.Snapshot.Topology)
	row := document.Snapshot.Lifecycle.Cut.Entries[0]
	require.False(t, row.TopologyReady)
	archive, err := snmptopology.InspectDiagnosticDocument(document)
	require.NoError(t, err)
	_, err = archive.Summary()
	require.NoError(t, err)
	_, err = archive.Replay(snmptopology.DefaultDiagnosticQueryOptions())
	require.ErrorContains(t, err, "no replayable topology")
	before, err := os.ReadFile(filepath.Join(snmpdiag.DirectoryPath(dir), snmpdiag.LifecycleFilename))
	require.NoError(t, err)
	require.NoError(t, process.Terminate(ctx))
	require.NoError(t, <-done)
	after, err := os.ReadFile(filepath.Join(snmpdiag.DirectoryPath(dir), snmpdiag.LifecycleFilename))
	require.NoError(t, err)
	require.Equal(t, before, after, "shutdown must preserve useful evidence, not publish cleared state")
	return document
}

type diagnosticTestDiscovery struct{ config confgroup.Config }

func (d diagnosticTestDiscovery) Run(ctx context.Context, out chan<- []*confgroup.Group) {
	config := confgroup.Config{
		"module":       "snmp",
		"name":         "invalid-device",
		"hostname":     "",
		"update_every": 10,
	}
	if d.config != nil {
		config = d.config
	}
	config.SetProvider("test")
	config.SetSourceType(confgroup.TypeUser)
	config.SetSource("file=test")
	select {
	case out <- []*confgroup.Group{{Source: "test", Configs: []confgroup.Config{config}}}:
	case <-ctx.Done():
		return
	}
	<-ctx.Done()
}

func TestSNMPRegistryInstancesHaveIndependentState(t *testing.T) {
	first, firstServices := NewRegistry(t.TempDir())
	second, secondServices := NewRegistry(t.TempDir())
	require.NotSame(t, firstServices.SNMPPublisher, secondServices.SNMPPublisher)
	require.NotEqual(
		t,
		pointerField(t, first["snmp"].Create(), "deviceStore"),
		pointerField(t, second["snmp"].Create(), "deviceStore"),
	)
	require.NotContains(t, collectorapi.DefaultRegistry, "snmp")
}
