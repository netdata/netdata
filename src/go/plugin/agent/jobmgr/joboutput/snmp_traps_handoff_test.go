// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"encoding/json"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/netdata/gosnmp"
	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/pkg/executable"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp/ddsnmp"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_topology"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/reversedns"
)

func TestDynCfgSNMPTrapJournalHandoff(t *testing.T) {
	// The production creator resolves its stock catalogue relative to plugins.d.
	execDir, err := filepath.Abs("../../../go.d/plugins.d")
	require.NoError(t, err)
	oldExecDir, oldCacheDir := executable.Directory, buildinfo.CacheDir
	executable.Directory, buildinfo.CacheDir = execDir, t.TempDir()
	t.Cleanup(func() { executable.Directory, buildinfo.CacheDir = oldExecDir, oldCacheDir })
	t.Setenv("NETDATA_LIB_DIR", t.TempDir())

	for _, tc := range []struct {
		name       string
		changePort bool
	}{
		{name: "same port"},
		{name: "new port", changePort: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logDir := t.TempDir()
			t.Setenv("NETDATA_LOG_DIR", logDir)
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

			applyUpdate := func(port int, versions []string, generation uint64) lifecycle.AppliedResourceTransaction {
				payload, err := json.Marshal(map[string]any{
					"listen": trapTestListenConfig(port), "versions": versions, "communities": []string{"example"},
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
			rejected := applyUpdate(oldPort, []string{"invalid"}, 3)
			require.Equal(t, 422, rejected.ResultStatus())
			sendTrapTestPacket(t, oldPort, journalDir, 2)

			newPort := oldPort
			if tc.changePort {
				newPort = trapTestUDPPort(t)
			}
			accepted := applyUpdate(newPort, []string{"v2c"}, 4)
			require.Equal(t, 202, accepted.ResultStatus())
			_, _, current = accepted.Ownership()
			if current == nil {
				current = runtimeTestApplyActivation(t, activations, cfg.FullName(), 5)
			}
			require.NotNil(t, current)
			current = runtimeTestApplyNotification(t, runtimeTestNotificationPlan(t, commands, "internal/jobs/runtime-ready"), current)
			require.NotNil(t, current)
			record, ok := graph.Lookup(cfg.FullName())
			require.True(t, ok)
			require.Equal(t, dyncfg.StatusRunning.String(), record.Status)
			sendTrapTestPacket(t, newPort, journalDir, 3)
		})
	}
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
			{Name: "1.3.6.1.6.3.1.1.4.1.0", Value: gosnmp.ObjectIdentifierValue("1.3.6.1.6.3.1.1.5.1")},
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
