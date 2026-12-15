// SPDX-License-Identifier: GPL-3.0-or-later

package acceptfunc

import (
	"context"
	"encoding/json"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpaccept"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFunctionChecksAccessBeforeLoadingSample(t *testing.T) {
	methods := Methods(10)
	require.Len(t, methods, 1)
	assert.Equal(t, "network-tcp-accept-overflows", methods[0].FunctionName)
	assert.True(t, methods[0].RequireCloud)
	assert.True(t, methods[0].ManagedInfo)
	assert.True(t, methods[0].RawRequest)
	assert.False(t, methods[0].HasHistory)
	assert.Equal(t, 10, methods[0].UpdateEvery)

	h := New(loadView(func() *tcpaccept.View {
		t.Fatal("request read the published snapshot")
		return nil
	}), 10)
	for _, permissions := range []string{"", "0x0001", "0x0003", "0x0011", "0x0012", "garbage"} {
		for _, info := range []bool{false, true} {
			response := h.HandleRaw(t.Context(), funcapi.RawMethodRequest{
				Method: methodID, Info: info, Permissions: permissions,
			})
			assert.Equal(t, 403, response.Status)
			assert.Nil(t, response.RawResponse)
		}
	}
	info := authorizedRequest()
	info.Info = true
	assert.Equal(t, &funcapi.FunctionResponse{}, h.HandleRaw(t.Context(), info))
}

func TestEmptyTableReportsCoverage(t *testing.T) {
	for name, test := range map[string]struct {
		unattributed, errors uint64
		gap                  bool
	}{
		"idle":           {},
		"unattributed":   {unattributed: 7},
		"observer error": {errors: 11},
		"detail gap":     {gap: true},
		"combined":       {unattributed: 7, errors: 11, gap: true},
	} {
		t.Run(name, func(t *testing.T) {
			var window tcpaccept.Window
			if test.gap {
				window.Reset()
			}
			through := time.Now().Add(-400 * time.Millisecond)
			interval := seal(through.Add(-time.Second), through, nil)
			interval.Unattributed = test.unattributed
			view := window.Add(interval, test.errors, 10)
			raw := New(publishedViews(view), 10).HandleRaw(t.Context(), authorizedRequest()).RawResponse
			require.NotNil(t, raw)
			rows := raw["data"].([][]any)
			assert.NotNil(t, rows)
			assert.Empty(t, rows)
			coverage := raw["tcp_accept_overflow_coverage"].(map[string]any)
			age := coverage["age_usec"].(int64)
			assert.GreaterOrEqual(t, age, int64(400_000))
			assert.Equal(t, map[string]any{
				"from":                interval.From.UnixMicro(),
				"through":             through.UnixMicro(),
				"latest_from":         interval.From.UnixMicro(),
				"scan_start":          interval.ScanStart.UnixMicro(),
				"scan_end":            interval.ScanEnd.UnixMicro(),
				"age_usec":            age,
				"expires":             through.Add(11 * time.Second).UnixMicro(),
				"latest_grouped":      uint64(0),
				"latest_unattributed": test.unattributed,
				"window_grouped":      uint64(0),
				"window_unattributed": test.unattributed,
				"warmup":              true,
				"churn":               false,
				"cadence":             false,
				"detail_gap":          test.gap,
				"observation_errors":  test.errors,
			}, coverage)
			assert.Equal(t, test.unattributed > 0 || test.errors > 0, raw["partial"])
			message := raw["retention_warning"].(string)
			assert.Contains(t, message, "No grouped overflows observed in the displayed window.")
			assert.Equal(t, test.gap, strings.Contains(message, "detail gap"))
			assert.Equal(t, test.unattributed > 0, strings.Contains(message, "attribution is incomplete"))
			assert.Equal(t, test.errors > 0, strings.Contains(message, "The number of missed overflows is unknown."))
		})
	}
}

func TestTableShowsExactListenerIdentityAndBoundEndpoint(t *testing.T) {
	var window tcpaccept.Window
	through := time.Now().Add(-time.Second)
	const cgroupID, namespace = 9007199254740993, 18446744073709551615
	groups := []tcpaccept.Group{
		{
			Key:      tcpaccept.Key{NetNS: namespace, Listener: 9007199254740995},
			CgroupID: cgroupID,
			Workload: "fixture.service",
			Address:  netip.MustParseAddr("::ffff:192.0.2.1"),
			Port:     443,
			Count:    6,
		},
		{
			Key:     tcpaccept.Key{NetNS: namespace, Listener: 9007199254740996},
			Address: netip.MustParseAddr("fe80::a"),
			Scope:   42,
			Port:    49152,
			Count:   4,
		},
		{
			Key:     tcpaccept.Key{NetNS: namespace, Listener: 9007199254740997},
			Address: netip.IPv4Unspecified(),
			Scope:   3,
			Port:    443,
			Count:   4,
		},
	}
	first := window.Add(seal(through.Add(-time.Second), through, groups), 0, 10)
	var live atomic.Pointer[tcpaccept.View]
	live.Store(first)
	h := New(&live, 10)
	raw := h.HandleRaw(t.Context(), authorizedRequest()).RawResponse
	require.NotNil(t, raw)
	assert.Equal(t, "latest_overflows", raw["default_sort_column"])
	assert.Equal(t, [][]any{
		{"fixture.service", "9007199254740993", "18446744073709551615", "9007199254740995", "IPv6", "::ffff:192.0.2.1",
			uint16(443), uint64(6), uint64(6), through.UnixMicro(), "18446744073709551615|9007199254740995"},
		{"Unresolved", "0", "18446744073709551615", "9007199254740996", "IPv6", "fe80::a%42",
			uint16(49152), uint64(4), uint64(4), through.UnixMicro(), "18446744073709551615|9007199254740996"},
		{"Unresolved", "0", "18446744073709551615", "9007199254740997", "IPv4", "0.0.0.0%3",
			uint16(443), uint64(4), uint64(4), through.UnixMicro(), "18446744073709551615|9007199254740997"},
	}, raw["data"])
	schema := raw["columns"].(map[string]any)
	for _, name := range []string{"workload", "netns", "family", "address"} {
		assert.Equal(t, "multiselect", schema[name].(map[string]any)["filter"])
	}
	for name, max := range map[string]float64{
		"port": 49152, "latest_overflows": 6, "window_overflows": 6, "last_affected": float64(through.UnixMicro()),
	} {
		field := schema[name].(map[string]any)
		assert.Equal(t, "range", field["filter"])
		assert.Equal(t, max, field["max"])
	}

	// Assembling another response must preserve a previous response's bounds.
	live.Store(window.Add(seal(through, through.Add(100*time.Millisecond), nil), 0, 10))
	latest := h.HandleRaw(t.Context(), authorizedRequest()).RawResponse
	require.NotNil(t, latest)
	assert.EqualValues(t, 0, latest["columns"].(map[string]any)["latest_overflows"].(map[string]any)["max"])
	assert.EqualValues(t, 6, schema["latest_overflows"].(map[string]any)["max"])
}

func TestFunctionRechecksPublicationAndCancellation(t *testing.T) {
	var window, replacement tcpaccept.Window
	now := time.Now()
	old := window.Add(seal(now.Add(-2*time.Second), now.Add(-time.Second), nil), 0, 10)
	fresh := window.Add(seal(old.Through, now, nil), 2, 10)
	restarted := replacement.Add(seal(old.Through, now, nil), 0, 10)
	stale := window.Add(seal(now.Add(-5*time.Second), now.Add(-4*time.Second), nil), 0, 1)
	for name, loads := range map[string][]*tcpaccept.View{
		"no sample":            {nil},
		"stale":                {stale},
		"cleared":              {old, nil},
		"replacement":          {old, restarted},
		"cleared during retry": {old, fresh, nil},
	} {
		t.Run(name, func(t *testing.T) {
			response := New(publishedViews(loads...), 10).HandleRaw(t.Context(), authorizedRequest())
			assert.Equal(t, 503, response.Status)
			assert.Nil(t, response.RawResponse)
		})
	}
	updated := New(publishedViews(old, fresh), 10).HandleRaw(t.Context(), authorizedRequest())
	require.NotNil(t, updated.RawResponse)
	coverage := updated.RawResponse["tcp_accept_overflow_coverage"].(map[string]any)
	assert.Equal(t, fresh.Through.UnixMicro(), coverage["through"])
	assert.EqualValues(t, 2, coverage["observation_errors"])

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	loads := 0
	h := New(loadView(func() *tcpaccept.View {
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

func TestMaximumTableFitsFunctionFrame(t *testing.T) {
	var window tcpaccept.Window
	now := time.Now()
	var view *tcpaccept.View
	for poll := range 4 {
		through := now.Add(time.Duration(poll-3) * time.Second)
		groups := make([]tcpaccept.Group, 1024)
		for i := range groups {
			groups[i] = tcpaccept.Group{
				Key: tcpaccept.Key{
					NetNS:    18446744073709551615,
					Listener: 18446744073709551615 - uint64(poll*len(groups)+i),
				},
				CgroupID: 18446744073709551615,
				Workload: strings.Repeat("<", 255), // JSON escapes each byte of a maximal cgroup leaf.
				Address:  netip.MustParseAddr("fe80:db8:a00b:d00d:1234:bada:1031:2111"),
				Scope:    4294967295,
				Port:     65535,
				Count:    4294967295,
			}
		}
		view = window.Add(seal(through.Add(-time.Second), through, groups), 0, 10)
	}
	raw := New(publishedViews(view), 10).HandleRaw(t.Context(), authorizedRequest()).RawResponse
	require.NotNil(t, raw)
	require.Len(t, raw["data"], 4096)
	payload, err := json.Marshal(raw)
	require.NoError(t, err)
	_, err = lifecycle.NewSealedResult(200, "application/json", payload)
	require.NoError(t, err)
}

func seal(from, through time.Time, groups []tcpaccept.Group) tcpaccept.Interval {
	return tcpaccept.Interval{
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

type loadView func() *tcpaccept.View

func (f loadView) Load() *tcpaccept.View { return f() }

func publishedViews(views ...*tcpaccept.View) loadView {
	return func() *tcpaccept.View {
		view := views[0]
		if len(views) > 1 {
			views = views[1:]
		}
		return view
	}
}
