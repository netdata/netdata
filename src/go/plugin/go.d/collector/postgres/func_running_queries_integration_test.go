// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Running Queries sends the value types its columns declare on every server version: durations as numbers of
// milliseconds and timestamps as epoch milliseconds, which the dashboard's duration and datetime renderers expect.
func TestRunningQueriesValueTypesPostgreSQL(t *testing.T) {
	dsn := testDSN(t, testDSNEnv)
	sleeper := openTestDB(t, dsn, "")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = sleeper.ExecContext(ctx, `SELECT pg_sleep(30), 4242 AS pgplans_running_marker`)
	}()
	t.Cleanup(func() { cancel(); <-done })

	c := newTestCollector(t, dsn)
	require.NoError(t, collectCycle(t, c))

	var row map[string]any
	require.Eventually(t, func() bool {
		for _, r := range functionRows(t, callRunningQueries(t, c)) {
			if strings.Contains(fmt.Sprint(r["query"]), "pgplans_running_marker") {
				row = r
				return true
			}
		}
		return false
	}, 10*time.Second, 100*time.Millisecond, "the sleeping session must appear")

	duration, ok := row["durationMs"].(float64)
	require.True(t, ok, "durationMs is %T, want float64", row["durationMs"])
	assert.GreaterOrEqual(t, duration, 0.0)
	assert.Less(t, duration, float64(time.Minute.Milliseconds()))

	now := time.Now().UnixMilli()
	for _, name := range []string{"queryStart", "xactStart", "backendStart", "stateChange"} {
		ms, ok := row[name].(int64)
		require.True(t, ok, "%s is %T, want int64 epoch milliseconds", name, row[name])
		assert.InDelta(t, now, ms, float64(time.Hour.Milliseconds()), name)
	}
}

func callRunningQueries(t *testing.T, c *Collector) *funcapi.FunctionResponse {
	t.Helper()
	ctx, cancel := funcapi.WithMethodTimeout(context.Background(), c.funcRouter, "running-queries")
	defer cancel()
	params, err := c.funcRouter.MethodParams(ctx, "running-queries")
	require.NoError(t, err)
	params = funcapi.MergeParamConfigs(methodRequiredParams("running-queries"), params)
	return c.funcRouter.Handle(ctx, "running-queries", funcapi.ResolveParams(params, map[string][]string{"__sort": {"durationMs"}}))
}
