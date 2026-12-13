// SPDX-License-Identifier: GPL-3.0-or-later

package retransmitfunc

import (
	"bytes"
	"context"
	"encoding/json"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpretransmit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRetransmissionFunctionDeclarationAndPermissions(t *testing.T) {
	methods := Methods(10)
	require.Len(t, methods, 1)
	method := methods[0]
	assert.Equal(t, "network-tcp-retransmissions", method.FunctionName)
	assert.True(t, method.RequireCloud)
	assert.True(t, method.RawRequest)
	assert.True(t, method.ManagedInfo)
	assert.False(t, method.HasHistory)
	assert.Empty(t, method.AcceptedParams)
	assert.Equal(t, 10, method.UpdateEvery)

	// Info and denied requests must never read the live sample.
	h := New(loadView(func() *tcpretransmit.View {
		t.Fatal("request touched the published view")
		return nil
	}), 10)
	for _, permissions := range []string{"", "0x0001", "0x0003", "0x0011", "0x0012", "garbage"} {
		for _, info := range []bool{false, true} {
			req := funcapi.RawMethodRequest{Method: methodID, Info: info, Permissions: permissions}
			response := h.HandleRaw(t.Context(), req)
			assert.Equal(t, 403, response.Status)
			assert.Nil(t, response.RawResponse)
		}
	}
	info := authorizedRequest()
	info.Info = true
	assert.Equal(t, &funcapi.FunctionResponse{}, h.HandleRaw(t.Context(), info))
}

func TestEmptyRetransmissionCoverage(t *testing.T) {
	for _, test := range []struct {
		name                    string
		unattributed, untracked uint64
		gap                     bool
	}{
		{name: "idle"},
		{name: "unattributed", unattributed: 7},
		{name: "untracked", untracked: 11},
		{name: "gap", gap: true},
		{name: "combined", unattributed: 7, untracked: 11, gap: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var window tcpretransmit.Window
			if test.gap {
				window.Reset()
			}
			through := time.Now().Add(-400 * time.Millisecond)
			interval := seal(through.Add(-time.Second), through, nil)
			interval.Unattributed = test.unattributed
			var live atomic.Pointer[tcpretransmit.View]
			live.Store(window.Add(interval, test.untracked, 10))
			raw := New(&live, 10).HandleRaw(t.Context(), authorizedRequest()).RawResponse
			require.NotNil(t, raw)
			assert.Equal(t, 3, raw["v"])
			assert.Zero(t, raw["expires"])
			assert.False(t, raw["has_history"].(bool))
			rows := raw["data"].([][]any)
			assert.NotNil(t, rows)
			assert.Empty(t, rows)
			coverage := raw["tcp_retransmission_coverage"].(map[string]any)
			assert.Equal(t, interval.From.UnixMicro(), coverage["from"])
			assert.Equal(t, interval.From.UnixMicro(), coverage["latest_from"])
			assert.Equal(t, through.UnixMicro(), coverage["through"])
			assert.Equal(t, interval.ScanStart.UnixMicro(), coverage["scan_start"])
			assert.Equal(t, interval.ScanEnd.UnixMicro(), coverage["scan_end"])
			assert.Equal(t, through.Add(11*time.Second).UnixMicro(), coverage["expires"])
			assert.GreaterOrEqual(t, coverage["age_usec"].(int64), int64(400_000))
			assert.EqualValues(t, 0, coverage["latest_grouped"])
			assert.EqualValues(t, 0, coverage["window_grouped"])
			assert.Equal(t, test.unattributed, coverage["latest_unattributed"])
			assert.Equal(t, test.unattributed, coverage["window_unattributed"])
			assert.Equal(t, test.untracked, coverage["untracked"])
			assert.True(t, coverage["warmup"].(bool))
			assert.Equal(t, test.gap, coverage["detail_gap"])
			message := raw["retention_warning"].(string)
			assert.Contains(t, message, "No grouped retries observed in the displayed window.")
			assert.Contains(t, message, "Sample age")
			assert.Equal(t, test.gap, strings.Contains(message, "detail gap"))
			assert.Equal(t, test.untracked > 0, strings.Contains(message, "Retransmissions on untracked opens are unknown"))
			partial := test.unattributed > 0 || test.untracked > 0
			assert.Equal(t, partial, strings.Contains(message, "attribution is incomplete"))
			assert.Equal(t, partial, raw["partial"])
		})
	}
}

func TestTableRetainsScopedAndMappedPeerIdentity(t *testing.T) {
	var window tcpretransmit.Window
	through := time.Now().Add(-500 * time.Millisecond)
	const cgroupID, namespace = 9007199254740993, 18446744073709551615
	linkLocal := tcpretransmit.Key{
		CgroupID: cgroupID,
		NetNS:    namespace,
		Address:  netip.MustParseAddr("fe80::a"),
		Port:     49152,
		Scope:    42,
	}
	mapped := tcpretransmit.Key{
		CgroupID: cgroupID,
		NetNS:    namespace,
		Address:  netip.MustParseAddr("::ffff:192.0.2.1"),
		Port:     443,
	}
	first := window.Add(seal(through.Add(-2*time.Second), through.Add(-time.Second), []tcpretransmit.Group{
		{Key: linkLocal, Count: 9}, {Key: mapped, Count: 5},
	}), 0, 10)
	second := window.Add(seal(first.Through, through, []tcpretransmit.Group{
		{Key: mapped, Workload: "test-workload", Count: 3},
	}), 0, 10)
	var live atomic.Pointer[tcpretransmit.View]
	live.Store(second)
	h := New(&live, 10)
	raw := h.HandleRaw(t.Context(), authorizedRequest()).RawResponse
	require.NotNil(t, raw)
	assert.Equal(t, "latest_segments", raw["default_sort_column"])
	rows := raw["data"].([][]any)
	require.Len(t, rows, 2)
	assert.Equal(t, []any{"test-workload", "9007199254740993", "18446744073709551615", "IPv6", "::ffff:192.0.2.1",
		uint16(443), uint64(3), uint64(8), through.UnixMicro()}, rows[0][:9])
	assert.Equal(t, []any{"Unresolved", "9007199254740993", "18446744073709551615", "IPv6", "fe80::a%42",
		uint16(49152), uint64(0), uint64(9), first.Through.UnixMicro()}, rows[1][:9])
	assert.NotEqual(t, rows[0][9], rows[1][9])
	coverage := raw["tcp_retransmission_coverage"].(map[string]any)
	assert.EqualValues(t, 3, coverage["latest_grouped"])
	assert.EqualValues(t, 17, coverage["window_grouped"])

	columns := raw["columns"].(map[string]any)
	for key, want := range map[string]float64{
		"port": 49152, "latest_segments": 3, "window_segments": 9, "last_affected": float64(through.UnixMicro()),
	} {
		column := columns[key].(map[string]any)
		assert.Equal(t, "range", column["filter"], key)
		assert.Equal(t, want, column["max"], key)
	}
	assert.Equal(t, "descending", columns["last_affected"].(map[string]any)["sort"])
	assert.Equal(t, "datetime_usec", columns["last_affected"].(map[string]any)["value_options"].(map[string]any)["transform"])
	idle := window.Add(seal(through, through.Add(100*time.Millisecond), nil), 0, 10)
	live.Store(idle)
	latest := h.HandleRaw(t.Context(), authorizedRequest()).RawResponse
	require.NotNil(t, latest)
	assert.EqualValues(t, 0, latest["columns"].(map[string]any)["latest_segments"].(map[string]any)["max"])
	assert.EqualValues(t, 3, columns["latest_segments"].(map[string]any)["max"])
}

func TestRetransmissionResponseRechecksPublicationAndCancellation(t *testing.T) {
	var window, replacement tcpretransmit.Window
	now := time.Now()
	old := window.Add(seal(now.Add(-2*time.Second), now.Add(-time.Second), nil), 0, 10)
	fresh := window.Add(seal(old.Through, now, nil), 2, 10)
	differentAttachment := replacement.Add(seal(old.Through, now, nil), 1, 10)
	expired := *fresh
	expired.Expires = expired.Through
	t.Run("adjacent poll", func(t *testing.T) {
		response := New(publishedViews(old, fresh, fresh), 10).HandleRaw(t.Context(), authorizedRequest())
		require.NotNil(t, response.RawResponse)
		coverage := response.RawResponse["tcp_retransmission_coverage"].(map[string]any)
		assert.Equal(t, fresh.Through.UnixMicro(), coverage["through"])
		assert.EqualValues(t, 2, coverage["untracked"])
	})
	for name, loads := range map[string][]*tcpretransmit.View{
		"no sample":            {nil},
		"stale sample":         {&expired},
		"cleared":              {old, nil},
		"restarted":            {old, differentAttachment},
		"stale at recheck":     {old, &expired},
		"cleared during retry": {old, fresh, nil},
	} {
		t.Run(name, func(t *testing.T) {
			response := New(publishedViews(loads...), 10).HandleRaw(t.Context(), authorizedRequest())
			assert.Equal(t, 503, response.Status)
			assert.Nil(t, response.RawResponse)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	loads := 0
	h := New(loadView(func() *tcpretransmit.View {
		loads++
		if loads == 2 {
			cancel()
		}
		return fresh
	}), 10)
	response := h.HandleRaw(ctx, authorizedRequest())
	assert.Equal(t, 499, response.Status)
	assert.Nil(t, response.RawResponse)
}

func TestMaximumRetransmissionTableConcurrentReaders(t *testing.T) {
	var window tcpretransmit.Window
	now := time.Now()
	var view *tcpretransmit.View
	for poll := range 4 {
		through := now.Add(time.Duration(poll-3) * time.Second)
		groups := make([]tcpretransmit.Group, 1024)
		for i := range groups {
			groups[i] = tcpretransmit.Group{
				Key: tcpretransmit.Key{
					CgroupID: 18446744073709551615 - uint64(poll*len(groups)+i),
					NetNS:    18446744073709551615,
					Address:  netip.MustParseAddr("fe80:db8:a00b:d00d:1234:bada:1031:2111"),
					Port:     65535,
					Scope:    4294967295,
				},
				Workload: strings.Repeat("<", 255), // Worst-case JSON escaping at the cgroup leaf length limit.
				Count:    4294967295,
			}
		}
		view = window.Add(seal(through.Add(-time.Second), through, groups), 0, 10)
	}
	var live atomic.Pointer[tcpretransmit.View]
	live.Store(view)
	h := New(&live, 10)
	const callers = 4
	responses := make(chan *funcapi.FunctionResponse, callers)
	var active sync.WaitGroup
	for range callers {
		active.Go(func() { responses <- h.HandleRaw(t.Context(), authorizedRequest()) })
	}
	active.Wait()
	close(responses)
	for response := range responses {
		require.NotNil(t, response.RawResponse)
		require.Len(t, response.RawResponse["data"], 4096)
	}
	payload, err := json.Marshal(h.HandleRaw(t.Context(), authorizedRequest()).RawResponse)
	require.NoError(t, err)
	assert.True(t, bytes.Contains(payload, []byte(`\u003c`)))
	_, err = lifecycle.NewSealedResult(200, "application/json", payload)
	require.NoError(t, err)
}

func seal(from, through time.Time, groups []tcpretransmit.Group) tcpretransmit.Interval {
	return tcpretransmit.Interval{
		From:      from,
		Through:   through,
		ScanStart: through.Add(100 * time.Microsecond),
		ScanEnd:   through.Add(200 * time.Microsecond),
		Groups:    groups,
	}
}

func authorizedRequest() funcapi.RawMethodRequest {
	return funcapi.RawMethodRequest{Method: methodID, Permissions: "0x0013"}
}

type loadView func() *tcpretransmit.View

func (f loadView) Load() *tcpretransmit.View { return f() }

func publishedViews(views ...*tcpretransmit.View) loadView {
	return func() *tcpretransmit.View {
		view := views[0]
		if len(views) > 1 {
			views = views[1:]
		}
		return view
	}
}
