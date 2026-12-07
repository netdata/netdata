// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

// newTestPlanHistory returns a plan history under a temporary directory with a host identity of its own.
func newTestPlanHistory(t *testing.T) *PlanHistory {
	t.Helper()
	state := t.TempDir()
	h := newPlanHistory(t.TempDir(), eventjournal.NewHostIdentity(func() eventjournal.HostConfig {
		return eventjournal.HostConfig{
			StateDir: state,
		}
	}))
	t.Cleanup(func() { _ = h.Finalize(context.Background()) })
	return h
}

// queryPlanHistory returns the fields of the plan history entries, newest first, as the Function reads them for
// payload.
func queryPlanHistory(t *testing.T, root, payload string) []map[string]any {
	t.Helper()
	resp := pgfunc.NewPlanHistoryHandler(root).HandleRaw(context.Background(), funcapi.RawMethodRequest{
		Method:  pgfunc.PlanHistoryMethodID,
		Payload: []byte(payload),
		Timeout: 5 * time.Second,
	})
	require.NotNil(t, resp.RawResponse, resp.Message)
	require.Equal(t, 200, resp.RawResponse["status"])
	columns, ok := resp.RawResponse["columns"].(map[string]any)
	require.True(t, ok)
	data, ok := resp.RawResponse["data"].([]any)
	require.True(t, ok)

	var entries []map[string]any
	for _, row := range data {
		values, ok := row.([]any)
		require.True(t, ok)
		entry := make(map[string]any)
		for name, col := range columns {
			index, ok := col.(map[string]any)["index"].(int)
			require.True(t, ok)
			if name == "timestamp" || strings.HasPrefix(name, "PGPLAN_") || name == "MESSAGE" || name == "PRIORITY" {
				if values[index] != nil {
					entry[name] = values[index]
				}
			}
		}
		entries = append(entries, entry)
	}
	return entries
}

func TestPlanHistory_WriteAndQuery(t *testing.T) {
	h := newTestPlanHistory(t)
	// The Function queries the last hour by default.
	at := time.Now().Truncate(time.Second).Add(-10 * time.Minute)
	h.now = func() time.Time { return at }
	assert.False(t, h.Available(), "no stream before the first event")

	ctx := context.Background()
	require.NoError(t, h.Write(ctx, "local", pgfunc.PlanEvent{
		Database:    "shop",
		User:        "app",
		QueryID:     -42,
		Event:       pgfunc.PlanEventObserved,
		Source:      pgfunc.PlanSourceGeneric,
		Fingerprint: "0123456789abcdef",
		Plan:        "Limit  (cost=1.00..2.00 rows=1 width=8)\n  ->  Seq Scan on orders o  (cost=0.00..1.00 rows=1 width=8)",
		Statement:   "SELECT * FROM orders o WHERE o.id = $1 LIMIT 1",
		StatementID: "WzE2Mzg0LCAxMCwgLTQyLCB0cnVlXQ",
		Message:     "Estimated generic plan observed: SELECT * FROM orders o WHERE o.id = $1 LIMIT 1 (shop · app): Limit → Seq Scan on orders (estimated cost 2.00)",
	}))
	h.now = func() time.Time { return at.Add(time.Minute) }
	require.NoError(t, h.Write(ctx, "replica", pgfunc.PlanEvent{
		QueryID:             7,
		Event:               pgfunc.PlanEventChanged,
		Source:              pgfunc.PlanSourcePgStatMonitor,
		Fingerprint:         "fedcba9876543210",
		PreviousFingerprint: "0123456789abcdef",
		EnginePlanID:        "1602979607",
		PlanTruncated:       true,
		Plan:                "Aggregate\n  ->  Index Only Scan using p3_orders_customer on p3_orders",
		PreviousPlan:        "Aggregate\n  ->  Seq Scan on p3_orders",
		HasStats:            true,
		Calls:               12,
		TotalTime:           3.25,
		CallsPercent:        75,
		Message:             "Recorded plan changed: SELECT count(*) FROM p3_orders WHERE customer = $1 (unknown · unknown): Aggregate → Seq Scan on p3_orders (25% of calls) → Aggregate → Index Only Scan using p3_orders_customer on p3_orders (75% of calls)",
	}))
	require.NoError(t, h.Finalize(ctx))
	assert.True(t, h.Available())
	assert.ErrorIs(t, h.Write(ctx, "local", pgfunc.PlanEvent{}), eventjournal.ErrClosed)

	assert.Equal(t, []map[string]any{
		{
			"timestamp":                   uint64(at.Add(time.Minute).UnixMicro()),
			"MESSAGE":                     "Recorded plan changed: SELECT count(*) FROM p3_orders WHERE customer = $1 (unknown · unknown): Aggregate → Seq Scan on p3_orders (25% of calls) → Aggregate → Index Only Scan using p3_orders_customer on p3_orders (75% of calls)",
			"PRIORITY":                    "notice",
			"PGPLAN_JOB":                  "replica",
			"PGPLAN_QUERYID":              "7",
			"PGPLAN_EVENT":                "changed",
			"PGPLAN_SOURCE":               "pg_stat_monitor",
			"PGPLAN_FINGERPRINT":          "fedcba9876543210",
			"PGPLAN_PREVIOUS_FINGERPRINT": "0123456789abcdef",
			"PGPLAN_ENGINE_PLAN_ID":       "1602979607",
			"PGPLAN_PLAN_TRUNCATED":       "true",
			"PGPLAN_PLAN":                 "Aggregate\n  ->  Index Only Scan using p3_orders_customer on p3_orders",
			"PGPLAN_PREVIOUS_PLAN":        "Aggregate\n  ->  Seq Scan on p3_orders",
			"PGPLAN_CALLS":                "12",
			"PGPLAN_CALLS_PERCENT":        "75.0",
			"PGPLAN_TOTAL_TIME_MS":        "3.250",
			"PGPLAN_MEAN_TIME_MS":         "0.271",
		},
		{
			"timestamp":             uint64(at.UnixMicro()),
			"MESSAGE":               "Estimated generic plan observed: SELECT * FROM orders o WHERE o.id = $1 LIMIT 1 (shop · app): Limit → Seq Scan on orders (estimated cost 2.00)",
			"PRIORITY":              "info",
			"PGPLAN_JOB":            "local",
			"PGPLAN_DATABASE":       "shop",
			"PGPLAN_USER":           "app",
			"PGPLAN_QUERYID":        "-42",
			"PGPLAN_EVENT":          "observed",
			"PGPLAN_SOURCE":         "generic",
			"PGPLAN_FINGERPRINT":    "0123456789abcdef",
			"PGPLAN_PLAN_TRUNCATED": "false",
			"PGPLAN_PLAN":           "Limit  (cost=1.00..2.00 rows=1 width=8)\n  ->  Seq Scan on orders o  (cost=0.00..1.00 rows=1 width=8)",
			"PGPLAN_STATEMENT":      "SELECT * FROM orders o WHERE o.id = $1 LIMIT 1",
			"PGPLAN_STATEMENT_ID":   "WzE2Mzg0LCAxMCwgLTQyLCB0cnVlXQ",
		},
	}, queryPlanHistory(t, h.root, `{"last": 10, "direction": "backward"}`))
}

func TestPlanHistory_DeclaresPlanComparison(t *testing.T) {
	h := newTestPlanHistory(t)
	at := time.Now().Truncate(time.Second).Add(-10 * time.Minute)
	h.now = func() time.Time { return at }
	ctx := context.Background()
	require.NoError(t, h.Write(ctx, "local", pgfunc.PlanEvent{
		QueryID:      7,
		Event:        pgfunc.PlanEventChanged,
		Source:       pgfunc.PlanSourceGeneric,
		Fingerprint:  "fedcba9876543210",
		Plan:         "Aggregate\n  ->  Index Only Scan using p3_orders_customer on p3_orders",
		PreviousPlan: "Aggregate\n  ->  Seq Scan on p3_orders",
		Message:      "Estimated generic plan changed",
	}))
	require.NoError(t, h.Finalize(ctx))

	resp := pgfunc.NewPlanHistoryHandler(h.root).HandleRaw(ctx, funcapi.RawMethodRequest{
		Method:  pgfunc.PlanHistoryMethodID,
		Payload: []byte(`{"last": 10, "direction": "backward"}`),
		Timeout: 5 * time.Second,
	})
	require.NotNil(t, resp.RawResponse, resp.Message)
	columns, ok := resp.RawResponse["columns"].(map[string]any)
	require.True(t, ok)

	compare := make(map[string]any)
	for name, col := range columns {
		if value, ok := col.(map[string]any)["compare_with"]; ok {
			compare[name] = value
		}
	}
	assert.Equal(t, map[string]any{"PGPLAN_PLAN": "PGPLAN_PREVIOUS_PLAN"}, compare)
}

func TestPlanHistory_NamesFields(t *testing.T) {
	h := newTestPlanHistory(t)
	h.now = func() time.Time { return time.Now().Add(-10 * time.Minute) }
	ctx := context.Background()
	require.NoError(t, h.Write(ctx, "local", pgfunc.PlanEvent{
		QueryID:     7,
		Event:       pgfunc.PlanEventObserved,
		Source:      pgfunc.PlanSourceGeneric,
		Fingerprint: "fedcba9876543210",
		Message:     "Estimated generic plan observed",
	}))
	require.NoError(t, h.Finalize(ctx))

	resp := pgfunc.NewPlanHistoryHandler(h.root).HandleRaw(ctx, funcapi.RawMethodRequest{
		Method:  pgfunc.PlanHistoryMethodID,
		Payload: []byte(`{"last": 10, "direction": "backward"}`),
		Timeout: 5 * time.Second,
	})
	require.NotNil(t, resp.RawResponse, resp.Message)
	assert.Equal(t, false, resp.RawResponse["show_ids"], "the dashboard shows the names")

	columns, ok := resp.RawResponse["columns"].(map[string]any)
	require.True(t, ok)
	names := make(map[string]string)
	for key, col := range columns {
		if strings.HasPrefix(key, "PGPLAN_") || key == "MESSAGE" {
			name, _ := col.(map[string]any)["name"].(string)
			assert.NotContains(t, []string{"", key}, name, "column %s shows a name", key)
			names[key] = name
		}
	}

	facets, ok := resp.RawResponse["facets"].([]any)
	require.True(t, ok)
	require.NotEmpty(t, facets)
	for _, facet := range facets {
		entry := facet.(map[string]any)
		id, _ := entry["id"].(string)
		assert.Equal(t, names[id], entry["name"], "facet %s keeps its field ID and shows its column's name", id)
	}
}

func TestPlanHistory_LinksQueryPlan(t *testing.T) {
	h := newTestPlanHistory(t)
	h.now = func() time.Time { return time.Now().Add(-10 * time.Minute) }
	ctx := context.Background()
	// Events written before events carried the statement ID have none.
	require.NoError(t, h.Write(ctx, "local", pgfunc.PlanEvent{
		QueryID:     7,
		Event:       pgfunc.PlanEventObserved,
		Source:      pgfunc.PlanSourceGeneric,
		Fingerprint: "fedcba9876543210",
		Message:     "Estimated generic plan observed",
	}))
	require.NoError(t, h.Finalize(ctx))

	resp := pgfunc.NewPlanHistoryHandler(h.root).HandleRaw(ctx, funcapi.RawMethodRequest{
		Method:  pgfunc.PlanHistoryMethodID,
		Payload: []byte(`{"last": 10, "direction": "backward"}`),
		Timeout: 5 * time.Second,
	})
	require.NotNil(t, resp.RawResponse, resp.Message)
	require.Equal(t, 200, resp.RawResponse["status"])
	assert.Equal(t, []funcapi.RowLink{{
		Name:     "Query Plan",
		Help:     "Show the current plans of this statement",
		Function: "postgres:query-plan",
		Selections: []funcapi.RowLinkSelection{
			{Param: funcapi.JobParamID, Column: "PGPLAN_JOB"},
			{Param: "statement", Column: "PGPLAN_STATEMENT_ID"},
		},
	}}, resp.RawResponse["row_links"])

	rows := queryPlanHistory(t, h.root, `{"last": 10, "direction": "backward"}`)
	require.Len(t, rows, 1)
	assert.NotContains(t, rows[0], "PGPLAN_STATEMENT_ID")
}

func TestPlanHistory_RecoversWhileErrorLoggingIsBlocked(t *testing.T) {
	h := newTestPlanHistory(t)
	log := &blockedHistoryLog{entered: make(chan struct{}), release: make(chan struct{})}
	defer close(log.release)
	h.Logger = logger.NewWithWriter(log)

	// A negative realtime timestamp makes the journal reject the queued entry.
	h.now = func() time.Time { return time.Unix(-1, 0) }
	require.NoError(t, h.Write(t.Context(), "test", pgfunc.PlanEvent{}))
	select {
	case <-log.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("journal failure was not reported")
	}

	h.now = time.Now
	done := make(chan error, 1)
	go func() {
		if err := h.Write(t.Context(), "test", pgfunc.PlanEvent{QueryID: 42, Message: "recovered"}); err != nil {
			done <- err
			return
		}
		done <- h.Finalize(context.Background())
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("journal recovery or shutdown waited for the log destination")
	}
	rows := queryPlanHistory(t, h.root, `{"last": 10, "direction": "backward"}`)
	require.Len(t, rows, 1)
	assert.Equal(t, "42", rows[0]["PGPLAN_QUERYID"])
}

func TestPlanHistory_StartupWarningAllowsRecoveryAndShutdown(t *testing.T) {
	h := newTestPlanHistory(t)
	first := newPlanHistory(h.root, h.host)
	t.Cleanup(func() { _ = first.Finalize(context.Background()) })
	require.NoError(t, first.Write(t.Context(), "test", pgfunc.PlanEvent{Message: "first writer"}))

	log := &blockedHistoryLog{entered: make(chan struct{}), release: make(chan struct{})}
	defer close(log.release)
	h.Logger = logger.NewWithWriter(log)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		h.Run(ctx)
		close(stopped)
	}()
	select {
	case <-log.entered: // startup reported the journal lease held by the first writer
	case <-time.After(5 * time.Second):
		t.Fatal("startup did not report the busy journal")
	}

	require.NoError(t, first.Finalize(context.Background()))
	require.NoError(t, h.Write(t.Context(), "test", pgfunc.PlanEvent{Message: "recovered writer"}))
	cancel()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("service shutdown waited for the startup warning")
	}
	require.NoError(t, h.Finalize(context.Background()))
	rows := queryPlanHistory(t, h.root, `{"last": 10, "direction": "backward"}`)
	require.Len(t, rows, 2)
	assert.Equal(t, "recovered writer", rows[0]["MESSAGE"])
}

type blockedHistoryLog struct {
	entered, release chan struct{}
}

func (l *blockedHistoryLog) Write(data []byte) (int, error) {
	close(l.entered)
	<-l.release
	return len(data), nil
}

func TestPlanHistory_RunStopsOnCancel(t *testing.T) {
	h := newTestPlanHistory(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		h.Run(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	require.NoError(t, h.Finalize(context.Background()))
}
