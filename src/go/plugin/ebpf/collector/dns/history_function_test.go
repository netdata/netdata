// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dnshistory"
)

func TestHistoryConfig(t *testing.T) {
	for _, raw := range []string{"{}", "query_history: null", "query_history: {}", "query_history: {enabled: false}"} {
		c := New(nil)
		require.NoError(t, yaml.Unmarshal([]byte(raw), c))
		require.NoError(t, c.Init(t.Context()))
		require.True(t, c.QueryHistory == nil || !c.QueryHistory.Enabled)
	}
	for _, tc := range []struct {
		config  string
		size    uint64
		age     time.Duration
		invalid bool
	}{
		{"{}", 256 << 20, 24 * time.Hour, false},
		{"{max_size: null, max_duration: null}", 256 << 20, 24 * time.Hour, false},
		{"{max_size: 16MB, max_duration: 3h}", 16 << 20, 3 * time.Hour, false},
		{`{max_size: "null", max_duration: "null"}`, 256 << 20, 24 * time.Hour, false},
		{`{max_duration: ""}`, 256 << 20, 24 * time.Hour, false},
		{`{max_duration: " "}`, 0, 0, true},
		{"{max_size: 8192KB}", 8 << 20, 24 * time.Hour, false},
		{"{max_size: 1MB}", 0, 0, true}, {"{max_duration: 0s}", 0, 0, true}, {"{max_duration: bad}", 0, 0, true},
	} {
		c := New(NewHistory())
		require.NoError(t, yaml.Unmarshal([]byte("query_history: {enabled: true, retention: "+tc.config+"}"), c))
		err := c.Init(t.Context())
		if tc.invalid {
			require.Error(t, err, tc.config)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, tc.size, c.historyPolicy.MaxSize)
		require.Equal(t, tc.age, c.historyPolicy.MaxDuration)
	}
}

func TestHistoryConfigRejectsUnknownOptions(t *testing.T) {
	for _, tc := range []struct{ config, key string }{
		{"{enabld: true}", "enabld"},
		{"{enabled: true, retention: {max_sise: 8MB}}", "max_sise"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			c := New(NewHistory())
			err := yaml.Unmarshal([]byte("query_history: "+tc.config), c)
			if err == nil {
				err = c.Init(t.Context())
			}
			require.ErrorContains(t, err, tc.key)
		})
	}
}

func historyTestEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv("NETDATA_LOG_DIR", t.TempDir())
	prefix := t.TempDir()
	t.Setenv("NETDATA_HOST_PREFIX", prefix)
	for rel, id := range map[string]string{"etc/machine-id": "1cb489cf64fe44ee9c3e012babca93ad", "proc/sys/kernel/random/boot_id": "321d8d85-e610-44f5-817f-21ceac4f5522"} {
		path := filepath.Join(prefix, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		require.NoError(t, os.WriteFile(path, []byte(id+"\n"), 0600))
	}
	oldState := buildinfo.VarLibDir
	buildinfo.VarLibDir = t.TempDir()
	t.Cleanup(func() { buildinfo.VarLibDir = oldState })
}

func startHistoryStore(t *testing.T) (*dnshistory.Store, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	store := NewHistory()
	go store.Run(ctx)
	return store, func() {
		cancel()
		ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		require.NoError(t, store.Finalize(ctx))
	}
}

func TestHistoryFunctionReturnsTiedObservationsAfterRestart(t *testing.T) {
	historyTestEnvironment(t)
	store, stop := startHistoryStore(t)
	t.Cleanup(stop)
	provider := HistoryProvider(store)
	decl := provider.Functions()[0]
	require.True(t, decl.RequireCloud)
	require.Equal(t, "logs", decl.Tags)
	h := provider.NewHandler().(funcapi.RawMethodHandler)
	req := funcapi.RawMethodRequest{Method: historyMethod, Permissions: "0x0003", Timeout: 3 * time.Second}
	require.Equal(t, 403, h.HandleRaw(t.Context(), req).Status)
	req.Permissions = "0x0013"
	fresh := h.HandleRaw(t.Context(), req).RawResponse
	require.Equal(t, 503, fresh["status"])
	require.Equal(t, dnshistory.StateDisabled, fresh["dns_coverage"].(dnshistory.Coverage).State)
	_, err := os.Stat(store.Dir())
	require.ErrorIs(t, err, os.ErrNotExist)
	pol, err := (HistoryConfig{}).policy()
	require.NoError(t, err)
	run := beginHistoryCapture(t, store, pol)
	now := time.Now().UnixMicro()
	for i := range 3 {
		run.Record(native.Event{StartUsec: now - 50, TimestampUsec: now, MonotonicUsec: 500, LatencyUsec: 50, Domain: fmt.Sprintf("reply-%d.example", i), IPVersion: 4, Protocol: 17, QueryType: 1})
	}
	run.Checkpoint(native.HistoryCheckpoint{AtUsec: now + 1, VerifiedThroughUsec: now + 1})
	run.End()
	stop()
	reopened, stopAgain := startHistoryStore(t)
	defer stopAgain()
	handler := HistoryProvider(reopened).NewHandler().(*historyHandler)
	req.Permissions = "0x0003"
	require.Equal(t, 403, handler.HandleRaw(t.Context(), req).Status)
	req.Permissions = "0x0013"
	req.Payload = []byte(fmt.Sprintf(`{"after":%d,"before":%d,"last":2}`, now, now))
	first := handler.HandleRaw(t.Context(), req).RawResponse
	require.Equal(t, 200, first["status"])
	require.Len(t, first["data"], 2)
	column := first["pagination"].(map[string]any)["column"].(string)
	index := first["columns"].(map[string]any)[column].(map[string]any)["index"].(int)
	anchor := first["data"].([]any)[1].([]any)[index].(uint64)
	req.Payload = []byte(fmt.Sprintf(`{"after":%d,"before":%d,"last":2,"anchor":%d,"data_only":true}`, now, now, anchor))
	second := handler.HandleRaw(t.Context(), req).RawResponse
	require.Len(t, second["data"], 1)

	var reads int
	counted := &historyHandler{
		store:              reopened,
		historyLogsHandler: afterJournalRead{handler.historyLogsHandler, func() { reads++ }},
	}
	// Coverage checkpoints and retention can change while the journal tail is idle.
	req.Payload = []byte(fmt.Sprintf(`{"after":%d,"before":%d,"if_modified_since":%d,"query":"never-matches.example"}`, now, now, now+time.Hour.Microseconds()))
	quiet := counted.HandleRaw(t.Context(), req).RawResponse
	require.Equal(t, 200, quiet["status"])
	require.Empty(t, quiet["data"])
	require.Equal(t, dnshistory.StateVerified, quiet["dns_coverage"].(dnshistory.Coverage).State)
	require.Equal(t, "No matching DNS queries", quiet["message"].(map[string]any)["title"])
	require.Equal(t, 1, reads)

	req.Payload = []byte(fmt.Sprintf(`{"after":%d,"before":%d,"if_modified_since":%d,"tail":true,"data_only":true,"anchor":%d}`, now, now, now+time.Hour.Microseconds(), anchor))
	tail := handler.HandleRaw(t.Context(), req).RawResponse
	require.Equal(t, 200, tail["status"])
	require.True(t, tail["_request"].(map[string]any)["tail"].(bool))
	require.Len(t, tail["data"], 1)
	require.Greater(t, tail["data"].([]any)[0].([]any)[index].(uint64), anchor)

	req.Payload = []byte(fmt.Sprintf(`{"after":%d,"before":%d,"if_modified_since":%d,"tail":true,"data_only":true}`, now, now, anchor))
	unanchored := handler.HandleRaw(t.Context(), req).RawResponse
	require.Equal(t, 200, unanchored["status"])
	require.Equal(t, tail["data"], unanchored["data"])

	// The dashboard carries this watermark into the next tail poll during idle.
	latest := tail["data"].([]any)[0].([]any)[index].(uint64)
	future := latest + uint64(time.Hour.Microseconds())
	for _, tc := range []struct {
		name      string
		watermark string
		want      uint64
		anchor    string
		selection string
		wantReads int
	}{
		{name: "anchored integer", watermark: fmt.Sprint(future), want: future, anchor: fmt.Sprintf(`,"anchor":%d`, latest), wantReads: 1},
		{name: "anchored exponent", watermark: fmt.Sprintf("%de0", future), want: future, anchor: fmt.Sprintf(`,"anchor":%d`, latest), wantReads: 1},
		{name: "unanchored", watermark: fmt.Sprint(latest), want: latest, wantReads: 1},
		{name: "no matching source", watermark: fmt.Sprint(latest), want: latest, anchor: fmt.Sprintf(`,"anchor":%d`, latest), selection: `,"selections":{"__logs_sources":["missing-source"]}`, wantReads: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req.Payload = []byte(fmt.Sprintf(`{"after":%d,"before":%d,"if_modified_since":%s,"data_only":true,"delta":true,"tail":true%s%s}`, now, now, tc.watermark, tc.anchor, tc.selection))
			reads = 0
			idle := counted.HandleRaw(t.Context(), req).RawResponse
			require.Equal(t, 200, idle["status"])
			require.Empty(t, idle["data"])
			require.Equal(t, tc.want, idle["last_modified"])
			echo := idle["_request"].(map[string]any)
			require.Equal(t, true, echo["tail"])
			require.Equal(t, "backward", echo["direction"])
			require.Equal(t, tc.want, echo["if_modified_since"])
			require.Contains(t, idle, "facets_delta")
			require.Equal(t, tc.wantReads, reads)
		})
	}
}

type afterJournalRead struct {
	historyLogsHandler
	after func()
}

func (r afterJournalRead) HandleRawWithFiles(ctx context.Context, req funcapi.RawMethodRequest) (*funcapi.FunctionResponse, []string) {
	resp, files := r.historyLogsHandler.HandleRawWithFiles(ctx, req)
	r.after()
	return resp, files
}

func TestHistoryFunctionReportsIncompleteScan(t *testing.T) {
	historyTestEnvironment(t)
	store, stop := startHistoryStore(t)
	defer stop()
	policy, err := (HistoryConfig{}).policy()
	require.NoError(t, err)
	policy.RotationDuration = time.Second
	run := beginHistoryCapture(t, store, policy)
	defer run.End()
	first := time.Now().UnixMicro()
	write := func(at int64) {
		run.Record(native.Event{StartUsec: at - 50, TimestampUsec: at, MonotonicUsec: 500, Domain: "rotation.example", IPVersion: 4, Protocol: 17, QueryType: 1})
		run.Checkpoint(native.HistoryCheckpoint{AtUsec: at + 1, VerifiedThroughUsec: at + 1})
		require.Equal(t, dnshistory.StateVerified, store.Coverage(t.Context(), first, at+1).State)
	}
	write(first)
	req := funcapi.RawMethodRequest{Method: historyMethod, Permissions: "0x0013", Payload: []byte(fmt.Sprintf(`{"after":%d,"before":%d}`, first, first))}
	stable := newHistoryHandler(store)
	duringRotation := &historyHandler{store: store, historyLogsHandler: afterJournalRead{stable.historyLogsHandler, func() {
		write(first + 5*time.Second.Microseconds())
	}}}
	rotated := duringRotation.HandleRaw(t.Context(), req).RawResponse
	require.Equal(t, reasonIncompleteQuery, rotated["dns_coverage"].(dnshistory.Coverage).Reason)
	require.Equal(t, true, rotated["partial"])
	retry := stable.HandleRaw(t.Context(), req).RawResponse
	require.Equal(t, dnshistory.StateVerified, retry["dns_coverage"].(dnshistory.Coverage).State)
	require.Len(t, retry["data"], 1)

	// An unverified path cannot participate in paging even if it is gone
	// by the recorder's post-scan inventory.
	files, err := filepath.Glob(filepath.Join(store.Dir(), "*", "*.journal"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	bad := filepath.Join(filepath.Dir(files[0]), "dns@05000000000000000000000000000000-0000000000000001-0000000000000001.journal")
	require.NoError(t, os.WriteFile(bad, []byte("invalid journal"), 0600))
	duringRemoval := &historyHandler{store: store, historyLogsHandler: afterJournalRead{stable.historyLogsHandler, func() {
		require.NoError(t, os.Remove(bad))
	}}}
	skipped := duringRemoval.HandleRaw(t.Context(), req).RawResponse
	require.Equal(t, 503, skipped["status"])
	require.NotContains(t, skipped, "data")
}

func writeHistoryArchive(t *testing.T, dir, source string, machine sdkjournal.UUID, timestamps ...int64) {
	t.Helper()
	journal, err := sdkjournal.NewLog(dir, sdkjournal.LogConfig{
		Source:              source,
		StrictSystemdNaming: true,
		Options:             sdkjournal.Options{MachineID: machine, BootID: sdkjournal.UUID{5}},
	})
	require.NoError(t, err)
	for i, at := range timestamps {
		require.NoError(t, journal.AppendMapWithOptions(map[string]string{
			dnshistory.FieldObserved: fmt.Sprint(at), dnshistory.FieldQueryName: source + ".example",
		}, sdkjournal.EntryOptions{
			RealtimeUsec: uint64(at), RealtimeUsecSet: true, MonotonicUsec: uint64(i + 1), MonotonicUsecSet: true,
		}))
	}
	require.NoError(t, journal.Close())
}

func TestHistoryFunctionRejectsFilesOutsideRecorderInventory(t *testing.T) {
	historyTestEnvironment(t)
	store, stop := startHistoryStore(t)
	defer stop()
	policy, err := (HistoryConfig{}).policy()
	require.NoError(t, err)
	run := beginHistoryCapture(t, store, policy)
	defer run.End()
	now := time.Now().UnixMicro()
	for i := int64(0); i < 2; i++ {
		at := now + i
		run.Record(native.Event{StartUsec: at - 50, TimestampUsec: at, MonotonicUsec: 500, Domain: "owned.example", IPVersion: 4, Protocol: 17, QueryType: 1})
	}
	run.Checkpoint(native.HistoryCheckpoint{AtUsec: now + 2, VerifiedThroughUsec: now + 2})
	require.Equal(t, dnshistory.StateVerified, store.Coverage(t.Context(), now, now+2).State)
	req := funcapi.RawMethodRequest{Method: historyMethod, Permissions: "0x0013", Payload: []byte(fmt.Sprintf(`{"after":%d,"before":%d,"last":2,"selections":{"__logs_sources":["all"]}}`, now, now+1))}
	handler := newHistoryHandler(store)
	owned := handler.HandleRaw(t.Context(), req).RawResponse
	require.Equal(t, 200, owned["status"])
	require.Len(t, owned["data"], 2)

	files, err := filepath.Glob(filepath.Join(store.Dir(), "*", "*.journal"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	machine, err := sdkjournal.ParseUUID(filepath.Base(filepath.Dir(files[0])))
	require.NoError(t, err)
	writeHistoryArchive(t, store.Dir(), "extra", machine, now)
	foreign := handler.HandleRaw(t.Context(), req).RawResponse
	require.Equal(t, 503, foreign["status"])
	require.NotContains(t, foreign, "data")
}

func TestHistoryFunctionRejectsArchiveOutsideValidatedInventory(t *testing.T) {
	historyTestEnvironment(t)
	dir := NewHistory().Dir()
	at := time.Now().Add(-time.Minute).UnixMicro()
	writeHistoryArchive(t, dir, dnshistory.Source, sdkjournal.UUID{1}, at)
	store, stop := startHistoryStore(t)
	defer stop()
	handler := newHistoryHandler(store)
	req := funcapi.RawMethodRequest{Method: historyMethod, Permissions: "0x0013", Payload: []byte(fmt.Sprintf(`{"after":%d,"before":%d}`, at, at))}
	quiet := handler.HandleRaw(t.Context(), req).RawResponse
	require.Equal(t, 200, quiet["status"])
	require.Len(t, quiet["data"], 1)
	req.Info = true
	require.Equal(t, 200, handler.HandleRaw(t.Context(), req).RawResponse["status"])
	req.Info = false

	files, err := filepath.Glob(filepath.Join(dir, "*", "dns@*.journal"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	archive, err := os.ReadFile(files[0])
	require.NoError(t, err)
	backup := filepath.Join(filepath.Dir(files[0]), "dns@backup.journal")
	require.NoError(t, os.WriteFile(backup, archive, 0600))
	unexpected := handler.HandleRaw(t.Context(), req).RawResponse
	require.Equal(t, 503, unexpected["status"])
	require.NotContains(t, unexpected, "data")
}

func TestHistoryFunctionWaitsForInitialPagingInventory(t *testing.T) {
	historyTestEnvironment(t)
	store := NewHistory()
	now := time.Now().UnixMicro()
	old := now - (48 * time.Hour).Microseconds()
	writeHistoryArchive(t, store.Dir(), dnshistory.Source, sdkjournal.UUID{1}, old)
	writeHistoryArchive(t, store.Dir(), dnshistory.Source, sdkjournal.UUID{2}, old, now-1)
	inventory, err := sdkjournal.InspectRootRetention(store.Dir(), dnshistory.Source)
	require.NoError(t, err)
	require.Len(t, inventory.Files, 2)
	require.Equal(t, uint64(old), inventory.Files[0].HeadRealtime)
	require.Equal(t, uint64(old), inventory.Files[1].HeadRealtime)

	ctx, cancel := context.WithCancel(context.Background())
	start := sync.OnceFunc(func() { go store.Run(ctx) })
	t.Cleanup(func() {
		start()
		cancel()
		ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		require.NoError(t, store.Finalize(ctx))
	})
	stable := newHistoryHandler(store)
	// Let the startup sweep remove one of the overlapping legacy files only
	// after the SDK reads both of them.
	duringOpen := &historyHandler{store: store, historyLogsHandler: afterJournalRead{stable.historyLogsHandler, start}}
	req := funcapi.RawMethodRequest{Method: historyMethod, Permissions: "0x0013", Payload: []byte(fmt.Sprintf(`{"after":%d,"before":%d,"last":2}`, old, now))}
	first := duringOpen.HandleRaw(t.Context(), req).RawResponse
	require.Equal(t, 503, first["status"])
	require.NotContains(t, first, "data")

	retry := stable.HandleRaw(t.Context(), req).RawResponse
	require.Equal(t, 200, retry["status"])
	require.Len(t, retry["data"], 2)
}

func TestHistoryFunctionWithholdsUnconfirmedPagingCursor(t *testing.T) {
	historyTestEnvironment(t)
	store, stop := startHistoryStore(t)
	t.Cleanup(stop)
	policy, err := (HistoryConfig{}).policy()
	require.NoError(t, err)
	run := beginHistoryCapture(t, store, policy)
	now := time.Now().UnixMicro()
	event := func(at int64) native.Event {
		return native.Event{StartUsec: at - 5, TimestampUsec: at, MonotonicUsec: 10,
			Domain: "paging.example", IPVersion: 4, Protocol: 17, QueryType: 1}
	}
	request := func(at int64, extra string) funcapi.RawMethodRequest {
		return funcapi.RawMethodRequest{Method: historyMethod, Permissions: "0x0013",
			Payload: []byte(fmt.Sprintf(`{"after":%d,"before":%d%s}`, at, at, extra))}
	}
	run.Record(event(now))
	require.NotNil(t, store.Coverage(t.Context(), now, now+1).Retained)
	handler := newHistoryHandler(store)
	run.Record(event(now + 1))
	// The separate SDK reader can see an append before the recorder confirms a flush.
	newPage := request(now+1, `,"data_only":true`)
	require.Eventually(t, func() bool {
		resp, _ := handler.HandleRawWithFiles(t.Context(), newPage)
		rows, _ := resp.RawResponse["data"].([]any)
		return len(rows) == 1
	}, 3*time.Second, time.Millisecond)
	withoutConfirmation := func(req funcapi.RawMethodRequest) map[string]any {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		interrupted := &historyHandler{store: store, historyLogsHandler: afterJournalRead{handler.historyLogsHandler, cancel}}
		return interrupted.HandleRaw(ctx, req).RawResponse
	}
	blocked := withoutConfirmation(newPage)
	require.EqualValues(t, 503, blocked["status"])
	require.NotContains(t, blocked, "data")
	require.NotContains(t, blocked, "last_modified")
	old := withoutConfirmation(request(now, ""))
	require.EqualValues(t, 200, old["status"])
	require.Len(t, old["data"], 1)
	require.Equal(t, dnshistory.ReasonRecorderBusy, old["dns_coverage"].(dnshistory.Coverage).Reason)
	retry := handler.HandleRaw(t.Context(), newPage).RawResponse
	require.EqualValues(t, 200, retry["status"])
	require.Len(t, retry["data"], 1)
}
