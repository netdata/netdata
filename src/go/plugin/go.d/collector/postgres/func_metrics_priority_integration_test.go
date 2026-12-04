// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryPlanMetricsPriorityPostgreSQL(t *testing.T) {
	cluster := openQueryPlanTestCluster(t, queryPlanTestDSNEnv)
	ctx := t.Context()
	dsn, admin := cluster.dsn, cluster.admin

	tag := strings.ToLower(rand.Text())
	role := "qp_priority_" + tag
	listing := "qp_listing_" + tag
	target := "qp_target_" + tag
	password := rand.Text()
	exec := func(t *testing.T, db *sql.DB, stmt string) {
		t.Helper()
		_, err := db.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}

	roleIdent := cluster.createLogin(t, role, password)
	exec(t, admin, "ALTER ROLE "+roleIdent+" CONNECTION LIMIT 2")
	exec(t, admin, "GRANT pg_monitor TO "+roleIdent)
	listingIdent := cluster.createDatabase(t, listing)
	targetIdent := cluster.createDatabase(t, target)
	listingDB := openTestDB(t, dsn, listing)
	exec(t, listingDB, "CREATE EXTENSION pg_stat_statements")
	require.NoError(t, listingDB.Close())
	targetDB := openTestDB(t, dsn, target)
	exec(t, targetDB, "CREATE TABLE public.plan_priority_fixture (value integer)")
	exec(t, targetDB, "GRANT SELECT ON public.plan_priority_fixture TO "+roleIdent)
	require.NoError(t, targetDB.Close())
	roleDSN := queryPlanTestRoleDSN(t, dsn, listing, role, password)
	workload := openTestDB(t, roleDSN, target)
	const statement = "SELECT value FROM public.plan_priority_fixture"
	exec(t, workload, statement)
	require.NoError(t, workload.Close())

	c := New()
	c.DSN = roleDSN
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(context.Background()) })

	deps := &planPriorityDeps{functionDeps: functionDeps{collector: c}}
	handler := pgfunc.NewRouter(deps, pgfunc.Config{Timeout: c.Timeout.Duration()}).(funcapi.RawMethodHandler)
	info := func(t *testing.T) string {
		t.Helper()
		r := handler.HandleRaw(ctx, funcapi.RawMethodRequest{Method: "query-plan", Info: true})
		require.Equal(t, http.StatusOK, r.Status, r.Message)
		require.Len(t, r.RequiredParams, 1)
		for _, option := range r.RequiredParams[0].Options {
			if strings.Contains(option.Name, statement) {
				require.False(t, option.Disabled, option.Name)
				return option.ID
			}
		}
		t.Fatal("the target statement was absent from the listing")
		return ""
	}
	id := info(t)
	plan := func(t *testing.T, status int) *funcapi.FunctionResponse {
		t.Helper()
		r := handler.HandleRaw(ctx, funcapi.RawMethodRequest{
			Method: "query-plan", Args: []string{"statement:" + id},
		})
		t.Logf("Query Plan HTTP %d: %s", r.Status, r.Message)
		assert.Equal(t, status, r.Status, r.Message)
		return r
	}

	t.Run("before first collection", func(t *testing.T) {
		r := plan(t, http.StatusServiceUnavailable)
		assert.Contains(t, r.Message, "metrics collection")
		assert.Zero(t, deps.targetOpens)
	})
	require.NoError(t, collectCycle(t, c))

	t.Run("two role slots", func(t *testing.T) {
		r := plan(t, http.StatusOK)
		require.NotEmpty(t, functionRows(t, r))
		require.NoError(t, collectCycle(t, c))
	})

	t.Run("listing database alone is full", func(t *testing.T) {
		exec(t, admin, "ALTER DATABASE "+listingIdent+" CONNECTION LIMIT 1")
		previousSharing := c.functionsShareMetricsUntil.Load()
		t.Cleanup(func() {
			_, err := admin.ExecContext(ctx, "ALTER DATABASE "+listingIdent+" CONNECTION LIMIT -1")
			assert.NoError(t, err)
			c.functionsShareMetricsUntil.Store(previousSharing)
			deps.afterListingConn = nil
		})
		require.Equal(t, id, info(t))
		require.Greater(t, c.functionsShareMetricsUntil.Load(), time.Now().UnixNano())
		opens := deps.targetOpens
		plan(t, http.StatusServiceUnavailable)
		assert.Equal(t, opens, deps.targetOpens, "target still has a free slot")

		// Expire the sharing window after acquiring the borrowed lease but before reading its statistics.
		deps.afterListingConn = func() { c.functionsShareMetricsUntil.Store(time.Now().Add(-time.Second).UnixNano()) }
		plan(t, http.StatusServiceUnavailable)
		deps.afterListingConn = nil
		assert.Equal(t, opens, deps.targetOpens, "the current request still borrowed its listing connection")
		require.NoError(t, collectCycle(t, c))
	})
	t.Run("listing capacity restored", func(t *testing.T) {
		require.NotEmpty(t, functionRows(t, plan(t, http.StatusOK)))
	})

	t.Run("target database alone refuses", func(t *testing.T) {
		exec(t, admin, "ALTER DATABASE "+targetIdent+" CONNECTION LIMIT 0")
		previousSharing := c.functionsShareMetricsUntil.Swap(0)
		t.Cleanup(func() {
			_, err := admin.ExecContext(ctx, "ALTER DATABASE "+targetIdent+" CONNECTION LIMIT -1")
			assert.NoError(t, err)
			c.functionsShareMetricsUntil.Store(previousSharing)
		})
		opens := deps.targetOpens
		r := plan(t, http.StatusServiceUnavailable)
		assert.Contains(t, r.Message, "the server refused a connection")
		assert.Equal(t, opens+1, deps.targetOpens)
		assert.Zero(t, c.functionsShareMetricsUntil.Load())
		require.NoError(t, collectCycle(t, c))
	})
	t.Run("target capacity restored", func(t *testing.T) {
		require.NotEmpty(t, functionRows(t, plan(t, http.StatusOK)))
	})

	t.Run("borrowed lease retires", func(t *testing.T) {
		exec(t, admin, "ALTER ROLE "+roleIdent+" CONNECTION LIMIT 1")
		previousSharing := c.functionsShareMetricsUntil.Load()
		t.Cleanup(func() {
			_, err := admin.ExecContext(ctx, "ALTER ROLE "+roleIdent+" CONNECTION LIMIT 2")
			assert.NoError(t, err)
			c.functionsShareMetricsUntil.Store(previousSharing)
			deps.afterListingConn = nil
			c.db.SetConnMaxLifetime(connMaxLifetime)
		})
		require.Equal(t, id, info(t)) // A refused Function connection starts the ordinary sharing window.
		require.Greater(t, c.functionsShareMetricsUntil.Load(), time.Now().UnixNano())
		deps.afterListingConn = func() { c.db.SetConnMaxLifetime(time.Nanosecond) }
		opens := deps.targetOpens
		plan(t, http.StatusServiceUnavailable)
		assert.Equal(t, opens, deps.targetOpens, "planning must leave the single slot to metrics")
		assert.Zero(t, c.db.Stats().OpenConnections, "the metrics lease was retired")
		deps.afterListingConn = nil
		c.db.SetConnMaxLifetime(connMaxLifetime)
		require.NoError(t, collectCycle(t, c), "the scheduled collection replaces the retired lease")
	})
}

type planPriorityDeps struct {
	functionDeps
	afterListingConn func()
	targetOpens      int
}

func (d *planPriorityDeps) Conn(ctx context.Context) (*sql.Conn, bool, error) {
	conn, borrowed, err := d.functionDeps.Conn(ctx)
	if err == nil && d.afterListingConn != nil {
		d.afterListingConn()
	}
	return conn, borrowed, err
}

func (d *planPriorityDeps) ConnectDatabase(ctx context.Context, database string) (pgfunc.PlanConn, error) {
	d.targetOpens++
	return d.functionDeps.ConnectDatabase(ctx, database)
}
