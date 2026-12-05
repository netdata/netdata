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
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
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
		Message:     "Generic plan in use Limit (fingerprint 0123456789abcdef) for query ID -42 in database shop as app",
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
		HasStats:            true,
		Calls:               12,
		TotalTime:           3.25,
		Message:             "Recorded plan changed to Aggregate",
	}))
	require.NoError(t, h.Finalize(ctx))
	assert.True(t, h.Available())
	assert.ErrorIs(t, h.Write(ctx, "local", pgfunc.PlanEvent{}), eventjournal.ErrClosed)

	assert.Equal(t, []map[string]any{
		{
			"timestamp":                   uint64(at.Add(time.Minute).UnixMicro()),
			"MESSAGE":                     "Recorded plan changed to Aggregate",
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
			"PGPLAN_CALLS":                "12",
			"PGPLAN_TOTAL_TIME":           "3.250",
		},
		{
			"timestamp":             uint64(at.UnixMicro()),
			"MESSAGE":               "Generic plan in use Limit (fingerprint 0123456789abcdef) for query ID -42 in database shop as app",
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
		},
	}, queryPlanHistory(t, h.root, `{"last": 10, "direction": "backward"}`))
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

func TestCreator(t *testing.T) {
	assert.Panics(t, func() { Creator(nil) })

	h := newTestPlanHistory(t)
	creator := Creator(h)

	collr, ok := creator.CreateV2().(*Collector)
	require.True(t, ok)
	assert.Same(t, h, collr.planHistory)

	agentFunctions := creator.AgentFunctions()
	require.Len(t, agentFunctions, 1)
	fn := agentFunctions[0]
	assert.Equal(t, pgfunc.PlanHistoryMethodID, fn.ID)
	assert.Equal(t, "postgres:plan-history", fn.FunctionName)
	assert.Equal(t, "logs", fn.ResponseType)
	assert.True(t, fn.RawRequest)
	assert.True(t, fn.RequireCloud)
	require.NotNil(t, fn.Available)
	assert.False(t, fn.Available())
	require.NoError(t, h.Write(t.Context(), "primary", pgfunc.PlanEvent{Message: "First plan recorded"}))
	assert.True(t, fn.Available())

	var shared []string
	for _, cfg := range creator.SharedFunctions() {
		shared = append(shared, cfg.ID)
	}
	assert.NotContains(t, shared, pgfunc.PlanHistoryMethodID)

	// Agent Functions run without a job: the handler reads the stream.
	assert.IsType(t, &eventjournal.LogsHandler{}, creator.MethodHandler(nil))
	var _ collectorapi.Creator = creator
}
