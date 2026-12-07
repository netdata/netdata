// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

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

func TestHistoryFunctionReturnsTiedObservationsAfterRestart(t *testing.T) {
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
	start := func() (*dnshistory.Store, func()) {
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
	store, stop := start()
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
	run := store.Begin(pol)
	now := time.Now().UnixMicro()
	for i := range 3 {
		run.Record(native.Event{StartUsec: now - 50, TimestampUsec: now, MonotonicUsec: 500, LatencyUsec: 50, Domain: fmt.Sprintf("reply-%d.example", i), IPVersion: 4, Protocol: 17, QueryType: 1})
	}
	run.Checkpoint(now+1, native.Stats{})
	run.End()
	stop()
	reopened, stopAgain := start()
	defer stopAgain()
	handler := HistoryProvider(reopened).NewHandler().(funcapi.RawMethodHandler)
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
}
