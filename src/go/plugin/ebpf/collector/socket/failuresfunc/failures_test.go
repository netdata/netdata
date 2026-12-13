// SPDX-License-Identifier: GPL-3.0-or-later

package failuresfunc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpoutcome"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEmptyFailureTableCoverage(t *testing.T) {
	for _, test := range []struct {
		name      string
		pending   uint64
		unknown   uint64
		omitted   uint64
		wantTitle string
	}{
		{name: "idle", wantTitle: "No classified unsuccessful TCP completions observed"},
		{name: "pending", pending: 5, wantTitle: "No classified unsuccessful TCP completions observed"},
		{name: "unknown", pending: 3, unknown: 7, wantTitle: "Partial TCP failure observations"},
		{name: "omitted", omitted: 8, wantTitle: "Partial TCP failure observations"},
		{name: "combined", unknown: 3, omitted: 11, wantTitle: "Partial TCP failure observations"},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Now()
			from, through := now.Add(-time.Minute), now.Add(-2*time.Second)
			scanStart := through.Add(-125 * time.Microsecond)
			view := &tcpoutcome.View{
				From:            from,
				ScanStart:       scanStart,
				Through:         through,
				Expires:         now.Add(time.Second),
				Pending:         test.pending,
				UnknownOutcomes: test.unknown,
				OmittedDetails:  test.omitted,
			}
			var live atomic.Pointer[tcpoutcome.View]
			live.Store(view)
			h := New(&live, 10)
			response := h.HandleRaw(t.Context(), authorizedRequest())
			raw := response.RawResponse
			require.NotNil(t, raw)
			rows := raw["data"].([][]any)
			assert.NotNil(t, rows)
			assert.Empty(t, rows)
			assert.Zero(t, raw["expires"])
			coverage := raw["tcp_failure_coverage"].(map[string]any)
			assert.Equal(t, test.pending, coverage["pending"])
			assert.Equal(t, test.unknown, coverage["unknown_outcomes"])
			assert.Equal(t, test.omitted, coverage["omitted_details"])
			assert.Equal(t, from.UnixMicro(), coverage["from"])
			assert.Equal(t, through.UnixMicro(), coverage["through"])
			assert.Equal(t, scanStart.UnixMicro(), coverage["scan_start"])
			assert.Equal(t, through.UnixMicro(), coverage["scan_end"])
			assert.Equal(t, test.unknown != 0 || test.omitted != 0, raw["partial"])
			message := raw["retention_warning"].(string)
			assert.Contains(t, message, test.wantTitle)
			assert.Contains(t, message, from.UTC().Format(time.RFC3339))
			assert.Contains(t, message, "Scan "+scanStart.UTC().Format("2006-01-02T15:04:05.000000Z")+
				" to "+through.UTC().Format("2006-01-02T15:04:05.000000Z"))
			assert.Contains(t, message, "one poll")
			assert.Contains(t, message, "Sample age")
			assert.Contains(t, message, fmt.Sprintf("Pending %d. Unknown outcomes %d. Omitted details %d.",
				test.pending, test.unknown, test.omitted))
		})
	}
}

func TestFailureTableRangeFiltersFollowSample(t *testing.T) {
	now := time.Now()
	var live atomic.Pointer[tcpoutcome.View]
	h := New(&live, 10)
	query := func(rows ...tcpoutcome.Row) map[string]any {
		t.Helper()
		live.Store(&tcpoutcome.View{
			From: now.Add(-time.Minute), ScanStart: now, Through: now, Expires: now.Add(time.Minute), Rows: rows,
		})
		resp := h.HandleRaw(t.Context(), authorizedRequest())
		require.NotNil(t, resp.RawResponse)
		return resp.RawResponse["columns"].(map[string]any)
	}
	a := tcpoutcome.Row{Port: 443, Count: 7, First: now.Add(-time.Second), Last: now.Add(-time.Second)}
	b := tcpoutcome.Row{Port: 5432, Count: 2, First: now.Add(-time.Minute), Last: now}
	both := query(a, b)
	one := query(b)
	empty := query()
	for key, want := range map[string]float64{
		"port": 5432, "count": 7, "first_seen": float64(a.First.UnixMilli()), "last_seen": float64(b.Last.UnixMilli()),
	} {
		col := both[key].(map[string]any)
		assert.Equal(t, "range", col["filter"], key)
		assert.Equal(t, want, col["max"], key)
		assert.NotContains(t, empty[key], "max", key)
	}
	assert.Equal(t, float64(2), one["count"].(map[string]any)["max"])
	assert.Contains(t, both["count"].(map[string]any)["name"], "Unsuccessful completions")
}

func TestFailureTableConcurrentMaximumResponse(t *testing.T) {
	now := time.Now()
	view := &tcpoutcome.View{
		From:      now.Add(-15 * time.Minute),
		ScanStart: now.Add(-time.Millisecond),
		Through:   now,
		Expires:   now.Add(time.Minute),
		Rows:      make([]tcpoutcome.Row, 2*4096),
	}
	for i := range view.Rows {
		view.Rows[i] = tcpoutcome.Row{
			CgroupID: 9007199254740993 + uint64(i),
			NetNS:    42424242,
			Workload: strings.Repeat("x", 62),
			Address:  netip.MustParseAddr("2001:0db8:0a0b:d00d:1234:bada:0001:0021"),
			Port:     65535,
			Outcome:  "closed_pending",
			Count:    444,
			First:    now.Add(-10 * time.Second),
			Last:     now.Add(-time.Duration(i) * time.Millisecond),
		}
	}
	var live atomic.Pointer[tcpoutcome.View]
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
		raw := response.RawResponse
		require.NotNil(t, raw)
		rows := raw["data"].([][]any)
		require.Len(t, rows, 2*4096)
		require.Equal(t, "9007199254740993", rows[0][1])
		require.Equal(t, "9007199254749184", rows[len(rows)-1][1])
		require.Equal(t, now.UnixMilli(), rows[0][9])
		payload, err := json.Marshal(raw)
		require.NoError(t, err)
		_, err = lifecycle.NewSealedResult(200, "application/json", payload)
		require.NoError(t, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	response := h.HandleRaw(ctx, authorizedRequest())
	assert.Equal(t, 499, response.Status)
	assert.Nil(t, response.RawResponse)
}

func TestFailureViewChangedDuringResponse(t *testing.T) {
	now := time.Now()
	sample := func(workload string, through time.Time, count uint64) *tcpoutcome.View {
		return &tcpoutcome.View{
			From: through.Add(-time.Minute), ScanStart: through.Add(-time.Millisecond),
			Through: through, Expires: through.Add(time.Minute),
			Rows: []tcpoutcome.Row{{
				Workload: workload, Address: netip.MustParseAddr("203.0.113.1"),
				Outcome: "refused", Count: count, First: through, Last: through,
			}},
		}
	}
	old := sample("previous", now.Add(-time.Second), 7)
	fresh := sample("replacement", now, 2)
	expired := sample("expired", now.Add(-2*time.Minute), 9)

	t.Run("successful poll", func(t *testing.T) {
		deps := &publishedViews{old, fresh, fresh}
		response := New(deps, 10).HandleRaw(t.Context(), authorizedRequest())
		raw := response.RawResponse
		require.NotNil(t, raw)
		require.Equal(t, 200, raw["status"])
		rows := raw["data"].([][]any)
		require.Len(t, rows, 1)
		assert.Equal(t, "replacement", rows[0][0])
		assert.Equal(t, uint64(2), rows[0][7])
		columns := raw["columns"].(map[string]any)
		assert.Equal(t, float64(2), columns["count"].(map[string]any)["max"])
		coverage := raw["tcp_failure_coverage"].(map[string]any)
		assert.Equal(t, fresh.Through.UnixMicro(), coverage["through"])
	})
	for name, views := range map[string]publishedViews{
		"cleared":               {old, nil},
		"expired":               {old, expired},
		"cleared on retry":      {old, fresh, nil},
		"another poll on retry": {old, fresh, sample("third", now, 3)},
	} {
		t.Run(name, func(t *testing.T) {
			response := New(&views, 10).HandleRaw(t.Context(), authorizedRequest())
			assert.Equal(t, 503, response.Status)
			assert.Nil(t, response.RawResponse)
		})
	}
}

// Each load observes the next publication, then the final view stays current.
type publishedViews []*tcpoutcome.View

func (v *publishedViews) Load() *tcpoutcome.View {
	view := (*v)[0]
	if len(*v) > 1 {
		*v = (*v)[1:]
	}
	return view
}

func authorizedRequest() funcapi.RawMethodRequest {
	return funcapi.RawMethodRequest{Method: methodID, Permissions: "0x0013"}
}
