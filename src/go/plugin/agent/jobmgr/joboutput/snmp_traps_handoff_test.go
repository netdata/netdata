// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netdata/gosnmp"
	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/stretchr/testify/require"
	collogpb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/pkg/executable"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	secretresolver "github.com/netdata/netdata/go/plugins/plugin/agent/secrets/resolver"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp/ddsnmp"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_topology"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/reversedns"
)

func TestDynCfgSNMPTrapJournalHandoff(t *testing.T) {
	setupTrapHandoffFixture(t)

	for _, tc := range []struct {
		name       string
		changePort bool
	}{
		{name: "same port"},
		{name: "new port", changePort: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logDir := withTrapLogDir(t)
			controller, graph, _, _, _ := newDynCfgJobTestHarness(t)
			creator := snmp_traps.Creator(ddsnmp.NewDeviceStore(), snmptopology.NewTrapEnrichmentHandle(), reversedns.New(reversedns.Config{}))
			creator.AgentFunctions = nil
			creator.MethodHandler = nil
			controller.modules["module"] = creator

			oldPort := trapTestUDPPort(t)
			cfg := factoryTestConfig(false).
				Set("listen", trapTestListenConfig(oldPort)).
				Set("versions", []any{"v2c"}).
				Set("communities", []any{"example"})
			activations := runtimeTestBindActivations(t, controller)
			current := runtimeTestStartAndSettle(t, controller, cfg, nil, 1)
			commands := runtimeTestNotifications(t, controller)
			require.NotNil(t, current)
			t.Cleanup(func() { stopRuntimeTestResource(t, current) })
			require.NoError(t, controller.configModules.Test(t.Context(), cfg), "test must run with the incumbent listening")

			journalDir := filepath.Join(logDir, "traps", cfg.Name())
			sendTrapTestPacket(t, oldPort, journalDir, 1)

			applyUpdate := func(listen map[string]any, versions []string, generation uint64) lifecycle.AppliedResourceTransaction {
				payload, err := json.Marshal(map[string]any{
					"listen": listen, "versions": versions, "communities": []string{"example"},
					"update_every": 2,
				})
				require.NoError(t, err)
				permit, _ := issueTestJobPermit(t, cfg.FullName(), generation)
				prepared, err := controller.Prepare(t.Context(), DynCfgJobRequest{
					Args: []string{"go.d:collector:module:job", "update"}, Payload: payload,
					HasPayload: true, ContentType: "application/json",
				}, current, lifecycle.ResourceTransactionScope{
					ID: cfg.FullName(), Current: current.Identity(),
					Successor: lifecycle.ResourceIdentity{ID: cfg.FullName(), Generation: generation},
				}, permit)
				require.NoError(t, err)
				applied, err := prepared.Apply(t.Context())
				require.NoError(t, err)
				return applied
			}
			rejected := applyUpdate(trapTestListenConfig(oldPort), []string{"invalid"}, 3)
			require.Equal(t, 422, rejected.ResultStatus())
			sendTrapTestPacket(t, oldPort, journalDir, 2)

			newPort := oldPort
			if tc.changePort {
				newPort = trapTestUDPPort(t)
			}
			conflictingListen := trapTestListenConfig(newPort)
			conflictingListen["endpoints"] = append(conflictingListen["endpoints"].([]any),
				map[string]any{"protocol": "udp", "address": "0.0.0.0", "port": newPort})
			conflictConfig, err := cfg.Clone()
			require.NoError(t, err)
			require.ErrorContains(t, controller.configModules.Test(t.Context(), conflictConfig.Set("listen", conflictingListen)),
				"wildcard listen overlap")
			rejected = applyUpdate(conflictingListen, []string{"v2c"}, 4)
			require.Equal(t, 422, rejected.ResultStatus())
			sendTrapTestPacket(t, oldPort, journalDir, 3)

			accepted := applyUpdate(trapTestListenConfig(newPort), []string{"v2c"}, 5)
			require.Equal(t, 202, accepted.ResultStatus())
			_, _, current = accepted.Ownership()
			if current == nil {
				current = runtimeTestApplyActivation(t, activations, cfg.FullName(), 6)
			}
			require.NotNil(t, current)
			current = runtimeTestApplyNotification(t, runtimeTestNotificationPlan(t, commands, "internal/jobs/runtime-ready"), current)
			require.NotNil(t, current)
			record, ok := graph.Lookup(cfg.FullName())
			require.True(t, ok)
			require.Equal(t, dyncfg.StatusRunning.String(), record.Status)
			sendTrapTestPacket(t, newPort, journalDir, 4)
		})
	}
}

const trapTestColdStartOID = "1.3.6.1.6.3.1.1.5.1"

func withTrapLogDir(t *testing.T) string {
	t.Helper()
	old := buildinfo.LogDir
	buildinfo.LogDir = t.TempDir()
	t.Cleanup(func() { buildinfo.LogDir = old })
	return buildinfo.LogDir
}

func setupTrapHandoffFixture(t *testing.T) {
	t.Helper()

	// The production creator resolves stock profiles relative to plugins.d.
	// Use a single-trap inventory so candidate checks exercise that loader
	// without making handoff timing depend on the full stock catalogue.
	root := t.TempDir()
	profiles := filepath.Join(root, "config", "go.d", "snmp.trap-profiles")
	stockDir := filepath.Join(profiles, "default")
	require.NoError(t, os.MkdirAll(stockDir, 0o755))

	const filename = "cold-start.yaml"
	profile := []byte(fmt.Sprintf(`traps:
  - oid: %s
    name: SNMPv2-MIB::coldStart
    category: state_change
    severity: notice
`, trapTestColdStartOID))
	require.NoError(t, os.WriteFile(filepath.Join(stockDir, filename), profile, 0o644))
	catalogue, err := json.Marshal(map[string]any{
		"cold-start": map[string]any{
			"file":      filename,
			"mibs":      []string{"SNMPv2-MIB"},
			"trap_oids": []string{trapTestColdStartOID},
			"sha256":    fmt.Sprintf("%x", sha256.Sum256(profile)),
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(profiles, "catalogue.json"), catalogue, 0o644))

	// Linux test containers may lack a system machine ID.
	etcDir := filepath.Join(root, "etc")
	require.NoError(t, os.MkdirAll(etcDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(etcDir, "machine-id"), []byte("0123456789abcdef0123456789abcdef\n"), 0o644))
	t.Setenv("NETDATA_HOST_PREFIX", root)

	oldExecDir, oldCacheDir := executable.Directory, buildinfo.CacheDir
	executable.Directory, buildinfo.CacheDir = filepath.Join(root, "plugins.d"), t.TempDir()
	t.Cleanup(func() { executable.Directory, buildinfo.CacheDir = oldExecDir, oldCacheDir })
	oldVarLibDir := buildinfo.VarLibDir
	buildinfo.VarLibDir = t.TempDir()
	t.Cleanup(func() { buildinfo.VarLibDir = oldVarLibDir })
}

func trapTestUDPPort(t *testing.T) int {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	port := conn.LocalAddr().(*net.UDPAddr).Port
	require.NoError(t, conn.Close())
	return port
}

func trapTestListenConfig(port int) map[string]any {
	return map[string]any{"endpoints": []any{
		map[string]any{"protocol": "udp", "address": "127.0.0.1", "port": port},
	}}
}

func sendTrapTestPacket(t *testing.T, port int, journalDir string, wantEntries uint64) {
	t.Helper()
	msg := gosnmp.Message{
		Version: gosnmp.Version2c, Community: "example", PDUType: gosnmp.SNMPv2Trap,
		VarBinds: []gosnmp.VarBind{
			{Name: "1.3.6.1.2.1.1.3.0", Value: gosnmp.TimeTicksValue(10)},
			{Name: "1.3.6.1.6.3.1.1.4.1.0", Value: gosnmp.ObjectIdentifierValue(trapTestColdStartOID)},
		},
	}
	payload, err := msg.Encode(nil)
	require.NoError(t, err)
	conn, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write(payload)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		paths, err := filepath.Glob(filepath.Join(journalDir, "*", "snmp-traps@*.journal"))
		if err != nil {
			return false
		}
		var entries uint64
		for _, path := range paths {
			reader, err := sdkjournal.OpenFileWithOptions(path, sdkjournal.ReaderOptions{})
			if err != nil {
				return false
			}
			entries += reader.Header().NEntries()
			_ = reader.Close()
		}
		return entries == wantEntries
	}, 5*time.Second, 25*time.Millisecond, "journal must preserve entries across handoff")
}

const testMirrorAuthorization = "synthetic-test-secret"

type stalledTrapExporter struct {
	collogpb.UnimplementedLogsServiceServer
	requests      atomic.Int64
	authenticated atomic.Bool
	started       chan struct{}
	canceled      chan struct{}
}

func (e *stalledTrapExporter) Export(ctx context.Context, req *collogpb.ExportLogsServiceRequest) (*collogpb.ExportLogsServiceResponse, error) {
	if len(req.ResourceLogs) == 0 {
		return &collogpb.ExportLogsServiceResponse{}, nil
	}
	if e.requests.Add(1) == 1 {
		md, _ := metadata.FromIncomingContext(ctx)
		auth := md.Get("authorization")
		e.authenticated.Store(len(auth) == 1 && auth[0] == testMirrorAuthorization)
		close(e.started)
		<-ctx.Done()
		close(e.canceled)
		return nil, ctx.Err()
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestDynCfgSNMPTrapHandoffBoundsStalledOTLPMirror(t *testing.T) {
	// Runtime loggers write to stderr. Isolate log capture from other tests.
	const helper = "NETDATA_TEST_STALLED_OTLP_MIRROR"
	if os.Getenv(helper) == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0],
			"-test.run=^TestDynCfgSNMPTrapHandoffBoundsStalledOTLPMirror$", "-test.v")
		cmd.Env = append(os.Environ(), helper+"=1")
		logs, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", logs)
		require.NotContains(t, string(logs), testMirrorAuthorization)
		require.Equal(t, 1, strings.Count(string(logs), "OTLP shutdown rejected=0 unsent=3 unconfirmed=1"))
		return
	}

	setupTrapHandoffFixture(t)
	logDir := withTrapLogDir(t)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcServer := grpc.NewServer()
	mirror := &stalledTrapExporter{started: make(chan struct{}), canceled: make(chan struct{})}
	collogpb.RegisterLogsServiceServer(grpcServer, mirror)
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)

	controller, _, _, _, _ := newDynCfgJobTestHarness(t)
	resolver, err := secretresolver.NewAtomicResolver(map[string]secretresolver.AtomicProvider{
		"fixture": secretresolver.AtomicProviderFunc(func(context.Context, string) ([]byte, error) {
			return []byte(testMirrorAuthorization), nil
		}),
	})
	require.NoError(t, err)
	controller.configModules.config.Configs = testConfigResolver(t, resolver, unavailableStoreScope)
	creator := snmp_traps.Creator(ddsnmp.NewDeviceStore(), snmptopology.NewTrapEnrichmentHandle(), reversedns.New(reversedns.Config{}))
	creator.AgentFunctions = nil
	creator.MethodHandler = nil
	controller.modules["module"] = creator

	oldPort := trapTestUDPPort(t)
	cfg := factoryTestConfig(false).
		Set("listen", trapTestListenConfig(oldPort)).
		Set("versions", []any{"v2c"}).
		Set("communities", []any{"example"}).
		Set("dedup", map[string]any{"enabled": false}).
		Set("otlp", map[string]any{
			"enabled": true, "endpoint": listener.Addr().String(), "request_timeout": "30s", "batch_size": 1,
			"headers": map[string]string{"authorization": "${fixture:authorization}"},
		})
	activations := runtimeTestBindActivations(t, controller)
	current := runtimeTestStartAndSettle(t, controller, cfg, nil, 1)
	commands := runtimeTestNotifications(t, controller)
	require.NotNil(t, current)
	t.Cleanup(func() {
		grpcServer.Stop()
		stopRuntimeTestResource(t, current)
	})

	const entries = 4
	journalDir := filepath.Join(logDir, "traps", cfg.Name())
	for i := 1; i <= entries; i++ {
		sendTrapTestPacket(t, oldPort, journalDir, uint64(i))
	}
	select {
	case <-mirror.started:
		require.True(t, mirror.authenticated.Load(), "the mirror must receive the resolved header")
	case <-time.After(time.Second):
		t.Fatal("expected a blocked mirror export before updating")
	}

	newPort := trapTestUDPPort(t)
	payload, err := json.Marshal(map[string]any{
		"listen": trapTestListenConfig(newPort), "versions": []string{"v2c"}, "communities": []string{"example"},
	})
	require.NoError(t, err)
	permit, _ := issueTestJobPermit(t, cfg.FullName(), 3)
	prepared, err := controller.Prepare(t.Context(), DynCfgJobRequest{
		Args: []string{"go.d:collector:module:job", "update"}, Payload: payload,
		HasPayload: true, ContentType: "application/json",
	}, current, lifecycle.ResourceTransactionScope{
		ID: cfg.FullName(), Current: current.Identity(),
		Successor: lifecycle.ResourceIdentity{ID: cfg.FullName(), Generation: 3},
	}, permit)
	require.NoError(t, err)
	started := time.Now()
	applied, err := prepared.Apply(t.Context())
	require.NoError(t, err)
	require.Equal(t, 202, applied.ResultStatus())
	select {
	case <-mirror.canceled:
	case <-time.After(8 * time.Second):
		t.Fatal("old mirror RPC was not canceled within the shutdown budget")
	}
	_, _, current = applied.Ownership()
	if current == nil {
		current = runtimeTestApplyActivation(t, activations, cfg.FullName(), 4)
	}
	require.NotNil(t, current)
	current = runtimeTestApplyNotification(t, runtimeTestNotificationPlan(t, commands, "internal/jobs/runtime-ready"), current)
	require.NotNil(t, current)
	require.Less(t, time.Since(started), 9*time.Second, "successor waited for the public 30s timeout")
	require.Equal(t, int64(1), mirror.requests.Load(), "expiry must stop new RPCs")
	sendTrapTestPacket(t, newPort, journalDir, entries+1)
}
