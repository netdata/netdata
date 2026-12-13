// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// TestQueryPlanRecordedShapesPgStatMonitor gives a statement more pg_stat_monitor plan IDs than
// functions.top_queries.limit: an index scan recorded once per literal value, and one sequential scan that takes more
// time than each index scan but less than all of them. Every plan ID counts toward its shape, so the index scan shape
// holds all its plan IDs and the most time, and auto shows it.
func TestQueryPlanRecordedShapesPgStatMonitor(t *testing.T) {
	cluster := openQueryPlanTestCluster(t, "NETDATA_POSTGRES_PGSM_TEST_DSN")
	ctx := t.Context()
	name, password := "qp_shapes_"+strings.ToLower(rand.Text()), rand.Text()
	role := cluster.createLogin(t, name, password)
	database := cluster.createDatabase(t, name)
	db := openTestDB(t, cluster.dsn, name)
	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	exec := func(stmt string) {
		t.Helper()
		_, err := conn.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	exec("CREATE EXTENSION pg_stat_monitor")
	// With recording on in the reader, pg_stat_monitor hides SELECT rows with no plan ID.
	exec("ALTER DATABASE " + database + " SET pg_stat_monitor.pgsm_enable_query_plan = off")
	exec("GRANT pg_monitor TO " + role)
	exec("CREATE TABLE readings (id integer PRIMARY KEY, value integer)")
	exec("INSERT INTO readings SELECT g, g FROM generate_series(1, 20000) g")
	exec("ANALYZE readings")
	exec("GRANT SELECT ON readings TO " + role)

	const limit = 2
	c := New()
	c.DSN = testRoleDSN(t, cluster.dsn, name, name, password)
	c.Functions.TopQueries.Limit = limit
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Check(ctx))

	// Earlier tests and the check share this cluster; start the view with the workload alone.
	exec("SELECT pg_stat_monitor_reset()")
	exec("SET pg_stat_monitor.pgsm_enable_query_plan = on")
	exec("SET ROLE " + role)
	// pg_stat_monitor records one plan ID per literal value: the index scan shape gets limit+1 plan IDs of about 20 ms.
	for id := 1; id <= limit+1; id++ {
		exec(fmt.Sprintf("SELECT value, pg_sleep(0.02) FROM readings WHERE id = %d", id))
	}
	// One sequential scan plan ID of about 35 ms: more than each index scan plan ID, less than all of them.
	exec("SET enable_indexscan = off")
	exec("SET enable_bitmapscan = off")
	exec("SELECT value, pg_sleep(0.035) FROM readings WHERE id = 1000")
	exec("RESET ROLE")
	exec("SET pg_stat_monitor.pgsm_enable_query_plan = off")

	raw, ok := c.funcRouter.(funcapi.RawMethodHandler)
	require.True(t, ok)
	info := raw.HandleRaw(ctx, funcapi.RawMethodRequest{Method: "query-plan", Info: true})
	require.Equal(t, 200, info.Status, info.Message)
	var statement string
	for _, option := range queryPlanStatementOptions(t, info) {
		if strings.HasPrefix(option.Name, "SELECT value, pg_sleep(") && strings.Contains(option.Name, " · "+name+" · "+name) {
			statement = option.ID
		}
	}
	require.NotEmpty(t, statement, "the workload statement is a Query Plan choice")

	resp := raw.HandleRaw(ctx, funcapi.RawMethodRequest{
		Method: "query-plan",
		Args:   []string{"statement:" + statement, "plan:auto"},
	})
	rows := functionRows(t, resp)
	require.NotEmpty(t, rows)
	assert.Equal(t, "readings_pkey", rows[0]["Index"], "auto shows the shape with the most time")

	var labels []string
	for _, param := range resp.RequiredParams {
		if param.ID != "plan" {
			continue
		}
		for _, option := range param.Options {
			if option.ID != "auto" && option.ID != "generic" {
				labels = append(labels, option.Name)
			}
		}
	}
	require.Len(t, labels, 2, "one choice per shape")
	var shares int
	for _, label := range labels {
		// A label reads "tables and indexes · share of time · mean · calls", then the plan IDs it groups.
		parts := strings.Split(label, " · ")
		require.Greater(t, len(parts), 1, label)
		var share int
		_, err := fmt.Sscanf(parts[1], "%d%% of time", &share)
		require.NoError(t, err, label)
		shares += share
	}
	assert.InDelta(t, 100, shares, 1, "the shapes hold all the statement's recorded time: %q", labels)
	assert.True(t, strings.HasPrefix(labels[0], "Index Scan using readings_pkey on readings · "), labels[0])
	assert.True(t, strings.HasSuffix(labels[0], fmt.Sprintf(" · %d plan IDs", limit+1)), labels[0])
	assert.True(t, strings.HasPrefix(labels[1], "Seq Scan on readings · "), labels[1])
	assert.True(t, strings.HasSuffix(labels[1], " · 1 call"), labels[1])
}
