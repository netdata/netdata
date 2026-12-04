// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"crypto/rand"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Run with NETDATA_POSTGRES_TEST_DSN pointing to an isolated cluster that preloads pg_stat_statements.
// This creates and drops its own database. The test role must be able to create a database and the extension.
func TestStatementCollectionPostgreSQL(t *testing.T) {
	dsn := os.Getenv("NETDATA_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("NETDATA_POSTGRES_TEST_DSN must name an isolated test cluster")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	admin := openTestDB(t, dsn, "")
	var version int
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT current_setting('server_version_num')::int`).Scan(&version))
	if version < pgVersion10 {
		t.Skip("statement collection requires PostgreSQL 10 or later")
	}

	name := "netdata_statements_" + strings.ToLower(rand.Text())
	database := pgx.Identifier{name}.Sanitize()
	_, err := admin.ExecContext(ctx, `CREATE DATABASE `+database+` TEMPLATE template0`)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := admin.ExecContext(ctx, `DROP DATABASE `+database)
		assert.NoError(t, err)
	})

	upgrade := version >= pgVersion14
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.Database = name
	cfg.RuntimeParams["pg_stat_statements.track"] = "top"
	if upgrade {
		cfg.RuntimeParams["pg_stat_statements.track"] = "all"
	}
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })
	exec := func(query string) {
		t.Helper()
		_, err := db.ExecContext(ctx, query)
		require.NoError(t, err, "%s", query)
	}
	if upgrade {
		exec(`CREATE EXTENSION pg_stat_statements WITH SCHEMA public VERSION '1.8'`)
		exec(`CREATE FUNCTION public.netdata_nested_statement() RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_sleep(0.002) FROM generate_series(1, 5);
END
$$`)
	} else {
		exec(`CREATE EXTENSION pg_stat_statements WITH SCHEMA public`)
	}

	t.Run("source identity preserves microseconds over the text protocol", func(t *testing.T) {
		var started time.Time
		require.NoError(t, db.QueryRowContext(ctx, `SELECT pg_postmaster_start_time()`).Scan(&started))

		textConfig := cfg.Copy()
		textConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
		textConfig.RuntimeParams["extra_float_digits"] = "-6"
		textConfig.RuntimeParams["DateStyle"] = "German, DMY"
		textConfig.RuntimeParams["TimeZone"] = "Europe/Athens"
		c := New()
		c.db = stdlib.OpenDB(*textConfig)
		t.Cleanup(func() { _ = c.db.Close() })

		src, err := c.detectStatementSource()
		require.NoError(t, err)
		require.NotNil(t, src)
		facts, err := c.doQueryStatementFacts(src)
		require.NoError(t, err)
		for _, id := range []statementSourceID{src.statementSourceID, facts.statementSourceID} {
			assert.Equal(t, version, id.serverVersion)
			assert.Equal(t, started.UTC().Format("2006-01-02T15:04:05.000000Z"), id.started)
		}
	})

	registered := stdlib.RegisterConnConfig(cfg)
	t.Cleanup(func() { stdlib.UnregisterConnConfig(registered) })
	c := New()
	c.DSN, c.UpdateEvery, c.MaxStatements = registered, 1, 20
	now := time.Now()
	c.now = func() time.Time { return now }
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Check(ctx))

	renderer := newChartRenderer()
	cycle := func(advance time.Duration) []manifestChart {
		t.Helper()
		// Advance only the collection schedule. PostgreSQL supplies real snapshot times and counters.
		now = now.Add(advance)
		require.NoError(t, collectCycle(t, c))
		return renderer.plan(t, c)
	}
	workload := func() {
		t.Helper()
		exec(`SELECT pg_sleep(0.002) FROM generate_series(1, 2)`)
		if upgrade {
			exec(`SELECT public.netdata_nested_statement()`)
		}
	}
	const workloadFilter = `FROM public.pg_stat_statements
WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
  AND query LIKE 'SELECT pg_sleep(%FROM generate_series(%'`
	workload()
	cycle(0)
	workload()
	charts := cycle(10 * time.Second)

	var queryID int64
	if !upgrade {
		require.NoError(t, db.QueryRowContext(ctx, `SELECT queryid `+workloadFilter).Scan(&queryID))
		assert.Positive(t, statementSeriesOf(c)[serverStatementSeries("calls")])
		assertStatementWorkload(t, charts, name, queryID)
		return
	}

	// PostgreSQL 14+ retains two entries with the same visible key when the extension SQL hides toplevel.
	require.NoError(t, db.QueryRowContext(ctx, `SELECT queryid `+workloadFilter+`
GROUP BY userid, dbid, queryid HAVING count(*) = 2 AND min(rows) = 4 AND max(rows) = 10`).Scan(&queryID))
	var capacity float64
	require.NoError(t, db.QueryRowContext(ctx, `SHOW pg_stat_statements.max`).Scan(&capacity))
	assertStatementEntriesOnly(t, c, capacity, "before extension upgrade")

	exec(`ALTER EXTENSION pg_stat_statements UPDATE`)
	var top, nested int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE toplevel), count(*) FILTER (WHERE NOT toplevel) `+
		workloadFilter+` AND queryid = $1`, queryID).Scan(&top, &nested))
	require.Equal(t, [2]int{1, 1}, [2]int{top, nested})

	// This shares the top-level query ID but returns a different row count, exposing any replay in the next window.
	exec(`SELECT pg_sleep(0.002) FROM generate_series(1, 7)`)
	cycle(10 * time.Second)
	assertStatementEntriesOnly(t, c, capacity, "first observation after the upgrade establishes a new baseline")

	workload()
	charts = cycle(10 * time.Second)
	assert.Positive(t, statementSeriesOf(c)[serverStatementSeries("calls")])
	assertStatementWorkload(t, charts, name, queryID)
}

func assertStatementEntriesOnly(t *testing.T, c *Collector, capacity float64, phase string) {
	t.Helper()
	series := statementSeriesOf(c)
	used, hasUsed := series[entriesSeries("used")]
	available, hasAvailable := series[entriesSeries("available")]
	assert.True(t, hasUsed && hasAvailable, "both statement entry counts must be present")
	assert.GreaterOrEqual(t, used, 2.0)
	assert.GreaterOrEqual(t, available, 0.0)
	assert.Equal(t, capacity, used+available, "reported entry capacity")
	assert.Equal(t, 2, len(series), "%s: only entry count series should be present", phase)
}

func assertStatementWorkload(t *testing.T, charts []manifestChart, database string, queryID int64) {
	t.Helper()
	values := make(map[string]float64)
	id := strconv.FormatInt(queryID, 10)
	for _, chart := range charts {
		if chart.Context != "postgres.statement_calls_rate" && chart.Context != "postgres.statement_rows_rate" {
			continue
		}
		if chart.Labels["database"] == database && chart.Labels["queryid"] == id {
			require.Len(t, chart.Dims, 1)
			require.NotNil(t, chart.Dims[0].Value)
			values[chart.Dims[0].Name] = *chart.Dims[0].Value
		}
	}
	require.Positive(t, values["calls"], "the test statement has a calls rate")
	assert.InDelta(t, 2*values["calls"], values["rows"], 1e-6, "two rows per top-level call")
}
