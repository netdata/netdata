// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
)

func TestCollector_PlanCaptureGate(t *testing.T) {
	tests := map[string]struct {
		history       bool
		disabled      bool
		planAll       bool
		maxStatements int64
		noPlanHistory bool
		want          bool
	}{
		"history on":                          {history: true, maxStatements: 10, want: true},
		"history off":                         {maxStatements: 10},
		"all statements with history on":      {history: true, planAll: true, maxStatements: 10, want: true},
		"all statements with history off":     {planAll: true, maxStatements: 10},
		"history off and query plan disabled": {disabled: true, maxStatements: 10},
		"query plan disabled":                 {history: true, disabled: true, maxStatements: 10},
		"no charted statements":               {history: true},
		"no plan history":                     {history: true, maxStatements: 10, noPlanHistory: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			if !tc.noPlanHistory {
				collr.planHistory = newTestPlanHistory(t)
			}
			collr.MaxStatements = tc.maxStatements
			collr.Functions.QueryPlan.History = tc.history
			collr.Functions.QueryPlan.Disabled = tc.disabled
			collr.Functions.QueryPlan.PlanAllStatements = tc.planAll
			require.NoError(t, collr.Init(context.Background()))
			defer collr.Cleanup(context.Background())

			assert.Equal(t, tc.want, collr.planCapture != nil)
			assert.Equal(t, tc.want, collr.captureQueue != nil)
		})
	}
}

func TestCollector_QueueCaptureKeepsTheLatestRanking(t *testing.T) {
	collr := New()
	collr.planCapture = &pgfunc.PlanCapture{}
	collr.captureQueue = make(chan []pgfunc.CaptureStatement, 1)

	collr.queueCapture([]statementKey{{dbid: 1, userid: 10, queryid: 7}})
	collr.queueCapture([]statementKey{{dbid: 2, userid: 20, queryid: -8}, {dbid: 3, userid: 30, queryid: 9}})

	require.Len(t, collr.captureQueue, 1)
	assert.Equal(t, []pgfunc.CaptureStatement{
		{DatabaseOID: 2, RoleOID: 20, QueryID: -8},
		{DatabaseOID: 3, RoleOID: 30, QueryID: 9},
	}, <-collr.captureQueue)

	// Without capture, rankings are not queued.
	off := New()
	off.queueCapture([]statementKey{{dbid: 1, userid: 10, queryid: 7}})
	assert.Nil(t, off.captureQueue)
}

func TestCollector_RunWithoutCapture(t *testing.T) {
	collr := New()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- collr.Run(ctx, func() { close(ready) }) }()

	<-ready
	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestCollector_RunSurvivesAFailedRound(t *testing.T) {
	collr := New()
	collr.planHistory = newTestPlanHistory(t)
	// A capture without a router panics in its round: the job must keep running.
	collr.planCapture = &pgfunc.PlanCapture{}
	collr.captureQueue = make(chan []pgfunc.CaptureStatement, 1)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- collr.Run(ctx, func() {}) }()

	collr.queueCapture([]statementKey{{dbid: 1, userid: 10, queryid: 7}})
	require.Eventually(t, func() bool { return len(collr.captureQueue) == 0 }, 5*time.Second, 10*time.Millisecond)
	// A second round is taken too: the loop survived the first.
	collr.queueCapture([]statementKey{{dbid: 1, userid: 10, queryid: 7}})
	require.Eventually(t, func() bool { return len(collr.captureQueue) == 0 }, 5*time.Second, 10*time.Millisecond)

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestCaptureFailures(t *testing.T) {
	tests := map[string]struct {
		failed map[int]int
		want   string
	}{
		"none":               {},
		"only not explained": {failed: map[int]int{400: 3}},
		"failures by status": {
			failed: map[int]int{503: 1, 400: 2, 500: 4},
			want:   "statements failed (4 with status 500, 1 with status 503); each retries after a growing number of rounds",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, captureFailures(tc.failed))
		})
	}
}

func TestPlanCapture_PrivateConnectionRefused(t *testing.T) {
	ctx := t.Context()
	c := New()
	c.Functions.QueryPlan.History = true
	var attempts, sessions atomic.Int32
	c.functionConns.pool = c.newDSNPool(refusedConnector{attempts: &attempts})
	c.db = c.newDSNPool(acceptingConnector{sessions: &sessions})
	c.functionConns.metrics.Store(c.db)
	t.Cleanup(func() { c.Cleanup(context.Background()) })

	metrics, err := c.db.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = metrics.Close() }()

	router := pgfunc.NewRouter(functionDeps{collector: c}, pgfunc.Config{
		Functions: c.Functions,
		Timeout:   75 * time.Millisecond,
	})
	round, err := router.NewPlanCapture().Round(ctx, time.Now(), []pgfunc.CaptureStatement{
		{DatabaseOID: 1, RoleOID: 2, QueryID: 3},
	}, func(ev pgfunc.PlanEvent) error {
		t.Errorf("reserved round wrote an event %+v", ev)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, "the metrics connection is reserved", round.Skipped)
	assert.EqualValues(t, 1, attempts.Load())
	assert.Zero(t, c.db.Stats().WaitCount, "capture must not queue for the metrics session")
}
