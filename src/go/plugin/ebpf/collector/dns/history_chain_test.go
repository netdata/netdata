// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dnshistory"
	"github.com/netdata/netdata/go/plugins/plugin/framework/filelock"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

func beginHistoryCapture(t *testing.T, store *dnshistory.Store, policy eventjournal.Policy) *dnshistory.Run {
	t.Helper()
	run, err := store.BeginCapture(t.Context(), policy, func(native.HistorySink) {})
	require.NoError(t, err)
	return run
}

func TestHistoryFunctionPagesAcrossMachineIDChanges(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux host-prefix identity files")
	}
	const (
		crashObservedEnv = "NETDATA_TEST_HISTORY_CHAIN_CRASH_OBSERVED"
		crashLogDirEnv   = "NETDATA_TEST_HISTORY_CHAIN_CRASH_LOG_DIR"
	)
	policy, err := (HistoryConfig{}).policy()
	require.NoError(t, err)
	transaction := func(i int, observed int64) native.Event {
		return native.Event{StartUsec: observed - 50, TimestampUsec: observed, MonotonicUsec: 500, Domain: fmt.Sprintf("machine-%d.example", i), IPVersion: 4, Protocol: 17, QueryType: 1}
	}
	if value := os.Getenv(crashObservedEnv); value != "" {
		observed, err := strconv.ParseInt(value, 10, 64)
		require.NoError(t, err)
		buildinfo.LogDir = os.Getenv(crashLogDirEnv)
		store, _ := startHistoryStore(t)
		beginHistoryCapture(t, store, policy).Record(transaction(0, observed))
		coverage := store.Coverage(t.Context(), observed, observed+1)
		require.NotNil(t, coverage.Retained)
		require.Equal(t, uint64(1), coverage.Retained.Rows)
		os.Exit(0) // Simulate process loss before the active file is archived.
	}

	historyTestEnvironment(t)
	machineIDPath := filepath.Join(os.Getenv("NETDATA_HOST_PREFIX"), "etc", "machine-id")
	firstMachine, secondMachine := sdkjournal.UUID{1}, sdkjournal.UUID{2}

	// Revisit the same observed microsecond on each restart, including when a
	// previously used machine ID is restored and its journal chain resumes.
	observed := time.Now().UnixMicro()
	require.NoError(t, os.WriteFile(machineIDPath, []byte(firstMachine.String()+"\n"), 0600))
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHistoryFunctionPagesAcrossMachineIDChanges$")
	child.Env = append(os.Environ(), fmt.Sprintf("%s=%d", crashObservedEnv, observed), crashLogDirEnv+"="+buildinfo.LogDir)
	output, err := child.CombinedOutput()
	require.NoError(t, err, "%s", output)
	firstActive := filepath.Join(dnshistory.New().Dir(), firstMachine.String(), dnshistory.Source+".journal")
	require.FileExists(t, firstActive)
	for i, machine := range []sdkjournal.UUID{secondMachine, firstMachine} {
		require.NoError(t, os.WriteFile(machineIDPath, []byte(machine.String()+"\n"), 0600))
		store, stop := startHistoryStore(t)
		run := beginHistoryCapture(t, store, policy)
		run.Record(transaction(i+1, observed))
		run.End()
		stop()
		require.NoFileExists(t, firstActive)
	}

	store, stop := startHistoryStore(t)
	defer stop()
	for _, machine := range []sdkjournal.UUID{firstMachine, secondMachine} {
		require.DirExists(t, filepath.Join(store.Dir(), machine.String()))
	}
	handler := newHistoryHandler(store)
	req := funcapi.RawMethodRequest{Method: historyMethod, Permissions: "0x0013"}
	window := fmt.Sprintf(`"after":%d,"before":%d,"last":2`, observed, observed)
	req.Payload = []byte("{" + window + "}")
	columnIndex := func(raw map[string]any, name string) int {
		t.Helper()
		columns := raw["columns"].(map[string]any)
		return columns[name].(map[string]any)["index"].(int)
	}
	var names []string
	var anchor uint64
	var timeIndex, cursorIndex, nameIndex int
	for i := range 2 {
		raw := handler.HandleRaw(t.Context(), req).RawResponse
		require.Equal(t, 200, raw["status"], raw["errorMessage"])
		if i == 0 {
			pagination := raw["pagination"].(map[string]any)
			timeIndex = columnIndex(raw, "timestamp")
			cursorIndex = columnIndex(raw, pagination["column"].(string))
			nameIndex = columnIndex(raw, dnshistory.FieldQueryName)
		}
		rows := raw["data"].([]any)
		require.Len(t, rows, 2-i)
		for _, row := range rows {
			cells := row.([]any)
			require.Equal(t, uint64(observed), cells[timeIndex])
			names = append(names, cells[nameIndex].(string))
			cursor := cells[cursorIndex].(uint64)
			if anchor != 0 {
				require.Less(t, cursor, anchor)
			}
			anchor = cursor
		}
		req.Payload = []byte(fmt.Sprintf(`{%s,"anchor":%d,"data_only":true}`, window, anchor))
	}
	require.Equal(t, []string{"machine-2.example", "machine-1.example", "machine-0.example"}, names)
	require.Empty(t, handler.HandleRaw(t.Context(), req).RawResponse["data"])
}

func TestHistoryFunctionDeclinesAmbiguousLegacyPaging(t *testing.T) {
	historyTestEnvironment(t)
	observed := uint64(time.Now().UnixMicro())
	for _, machine := range []sdkjournal.UUID{{1}, {2}} {
		log, err := sdkjournal.NewLog(dnshistory.New().Dir(), sdkjournal.LogConfig{
			Source: dnshistory.Source, StrictSystemdNaming: true, RootRetention: true,
			Options: sdkjournal.Options{MachineID: machine, BootID: sdkjournal.UUID{3}, Compact: true},
		})
		require.NoError(t, err)
		require.NoError(t, log.AppendMapWithOptions(map[string]string{
			dnshistory.FieldObserved: fmt.Sprint(observed), dnshistory.FieldQueryName: machine.String(),
		}, sdkjournal.EntryOptions{RealtimeUsec: observed, RealtimeUsecSet: true, MonotonicUsec: 1, MonotonicUsecSet: true}))
		if machine[0] == 2 {
			require.NoError(t, log.AppendMapWithOptions(map[string]string{
				dnshistory.FieldObserved: fmt.Sprint(observed + 10), dnshistory.FieldQueryName: "later.example",
			}, sdkjournal.EntryOptions{RealtimeUsec: observed + 10, RealtimeUsecSet: true, MonotonicUsec: 2, MonotonicUsecSet: true}))
		}
		require.NoError(t, log.Close())
	}

	req := funcapi.RawMethodRequest{Method: historyMethod, Permissions: "0x0013", Payload: []byte(fmt.Sprintf(`{"after":%d,"before":%d,"last":2}`, observed, observed))}

	t.Run("owner unavailable before first inventory", func(t *testing.T) {
		lease := filelock.New(dnshistory.New().Dir())
		locked, err := lease.Lock("dns-history")
		require.NoError(t, err)
		require.True(t, locked)
		t.Cleanup(func() { require.NoError(t, lease.Unlock("dns-history")) })
		store, stop := startHistoryStore(t)
		defer stop()
		result := newHistoryHandler(store).HandleRaw(t.Context(), req).RawResponse
		require.Equal(t, 503, result["status"])
		require.NotContains(t, result, "pagination")
	})
	store, stop := startHistoryStore(t)
	defer stop()
	handler := newHistoryHandler(store)
	info := req
	info.Info = true
	metadata := handler.HandleRaw(t.Context(), info).RawResponse
	require.Equal(t, 200, metadata["status"])
	require.Contains(t, metadata, "accepted_params")
	raw := handler.HandleRaw(t.Context(), req).RawResponse
	require.Equal(t, 503, raw["status"], raw["errorMessage"])
	coverage := raw["dns_coverage"].(dnshistory.Coverage)
	require.Equal(t, dnshistory.StateUnknown, coverage.State)
	require.Equal(t, "journal_paging_ambiguous", coverage.Reason)
	require.Contains(t, raw["errorMessage"], "overlapping journal times")
	_, hasPage := raw["pagination"]
	require.False(t, hasPage)

	later := observed + 10
	req.Payload = []byte(fmt.Sprintf(`{"after":%d,"before":%d,"last":2}`, later, later))
	raw = handler.HandleRaw(t.Context(), req).RawResponse
	require.Equal(t, 200, raw["status"], raw["errorMessage"])
	require.Len(t, raw["data"], 1)
}
