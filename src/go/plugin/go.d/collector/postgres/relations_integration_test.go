// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Run against an isolated PostgreSQL cluster; this test creates databases and relations.
func TestRelationSelectionPostgreSQL(t *testing.T) {
	dsn := testDSN(t, testDSNEnv)
	ctx := context.Background()
	c := New()
	c.DSN = dsn
	c.DBSelector = "*"
	c.MaxDBTables, c.MaxDBIndexes = 1, 1
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })
	db, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	var primaryName string
	require.NoError(t, db.QueryRow(`SELECT current_database()`).Scan(&primaryName))
	dropTestDatabase(ctx, t, db, "netdata_top_secondary")
	_, err = db.Exec(`DROP TABLE IF EXISTS a,b,c`)
	require.NoError(t, err)
	// The secondary database gets its tables from a template, so no session uses it before the first collection.
	// Before PostgreSQL 15 its stats_reset then stays NULL until the statistics collector first records activity in
	// it, and the timestamp the second collection reads must not count as a statistics reset.
	dropTestDatabase(ctx, t, db, "netdata_top_template")
	_, err = db.Exec(`CREATE DATABASE netdata_top_template`)
	require.NoError(t, err)
	seed, err := c.openSecondaryConnection("netdata_top_template")
	require.NoError(t, err)
	_, err = seed.Exec(`CREATE TABLE a(id int PRIMARY KEY); CREATE TABLE b(id int PRIMARY KEY); CREATE TABLE c(id int PRIMARY KEY)`)
	_ = seed.Close()
	require.NoError(t, err)
	_, err = db.Exec(`CREATE DATABASE netdata_top_secondary TEMPLATE netdata_top_template`)
	require.NoError(t, err)
	dropTestDatabase(ctx, t, db, "netdata_top_template")
	_, err = db.Exec(`CREATE TABLE a(id int PRIMARY KEY, value text); CREATE TABLE b(id int PRIMARY KEY, value text); CREATE TABLE c(id int PRIMARY KEY, value text); INSERT INTO a SELECT n, repeat('x',100) FROM generate_series(1,1000) n; ANALYZE a`)
	require.NoError(t, err)
	if os.Getenv("NETDATA_POSTGRES_QUERY_PLAN_DIR") != "" {
		_, err = db.Exec(`DROP SCHEMA IF EXISTS cardinality CASCADE; CREATE SCHEMA cardinality; DO $$ BEGIN FOR n IN 1..200 LOOP EXECUTE format('CREATE TABLE cardinality.t%s(id int PRIMARY KEY)',n); END LOOP; END $$`)
		require.NoError(t, err)
	}
	require.NoError(t, collectCycle(t, c))
	assert.Empty(t, c.relationsFor(c.db).tables.selected)
	// Indexes rank by size from the first observation: a_pkey is the largest.
	assert.Equal(t, []string{"a_pkey"}, selectedNames(c.relationsFor(c.db).indexes))
	secondary := c.secondaryDBs["netdata_top_secondary"]
	require.NotNil(t, secondary)
	require.NotNil(t, secondary.db)
	assert.Empty(t, c.relationsFor(secondary.db).tables.selected)
	// Equal sizes fall back to name order; all three indexes are in public.
	assert.Equal(t, []string{"a_pkey"}, selectedNames(c.relationsFor(secondary.db).indexes))
	secondaryWork, err := c.openSecondaryConnection("netdata_top_secondary")
	require.NoError(t, err)
	_, err = secondaryWork.Exec(`INSERT INTO c SELECT n FROM generate_series(1,3000) n`)
	_ = secondaryWork.Close()
	require.NoError(t, err)
	// A separate workload connection publishes its statistics when it closes (also on PostgreSQL 14).
	work, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	_, err = work.Exec(`INSERT INTO b SELECT n, repeat('x',100) FROM generate_series(1,2000) n; SET enable_seqscan = off; DO $$ BEGIN FOR n IN 1..100 LOOP PERFORM * FROM a WHERE id=1; END LOOP; END $$`)
	require.NoError(t, err)
	require.NoError(t, work.Close())
	require.Eventually(t, func() bool {
		var inserts, scans int64
		if db.QueryRow(`SELECT n_tup_ins FROM pg_stat_user_tables WHERE relname='b'`).Scan(&inserts) != nil {
			return false
		}
		if db.QueryRow(`SELECT idx_scan FROM pg_stat_user_indexes WHERE indexrelname='a_pkey'`).Scan(&scans) != nil {
			return false
		}
		var secondaryInserts int64
		if secondary.db.QueryRow(`SELECT n_tup_ins FROM pg_stat_user_tables WHERE relname='c'`).Scan(&secondaryInserts) != nil {
			return false
		}
		return inserts >= 2000 && scans >= 100 && secondaryInserts >= 3000
	}, 10*time.Second, 100*time.Millisecond)
	require.NoError(t, collectCycle(t, c))
	mx := committedSeries(c)
	r := c.relationsFor(c.db)
	require.Len(t, r.tables.selected, 1)
	require.Len(t, r.indexes.selected, 1)
	for _, row := range r.tables.selected {
		assert.Equal(t, "b", row.name)
	}
	for _, row := range r.indexes.selected {
		assert.Equal(t, "a_pkey", row.name)
		assert.Equal(t, "a", row.table)
	}
	for _, row := range c.relationsFor(secondary.db).tables.selected {
		assert.Equal(t, "c", row.name)
	}
	assert.Contains(t, mx, tableSeries("table_n_tup_ins", "netdata_top_secondary", "public", "c"))
	assert.NotContains(t, mx, tableSeries("table_n_tup_ins", "netdata_top_secondary", "public", "a"))
	assert.Contains(t, mx, tableSeries("table_n_tup_ins", primaryName, "public", "b"))
	assert.NotContains(t, mx, tableSeries("table_n_tup_ins", primaryName, "public", "a"))
	assert.Contains(t, mx, indexSeries("index_size", primaryName, "public", "a", "a_pkey"))
	// Exercise real bound SQL, including bloat for selected indexes on unselected tables.
	require.NoError(t, c.collectBloatIn(c.db))
	require.NoError(t, c.collectNullColumnsIn(c.db))
	if dir := os.Getenv("NETDATA_POSTGRES_QUERY_PLAN_DIR"); dir != "" {
		require.NoError(t, os.MkdirAll(dir, 0700))
		for name, test := range map[string]struct {
			query string
			args  []any
		}{
			"table_activity":    {query: queryRelationActivity(false)},
			"index_activity":    {query: queryRelationActivity(true)},
			"tables_unlimited":  {query: queryStatUserTables(false)},
			"tables_top":        {query: queryStatUserTables(true), args: []any{r.tables.oids()}},
			"io_unlimited":      {query: queryStatIOUserTables(false)},
			"io_top":            {query: queryStatIOUserTables(true), args: []any{r.tables.oids()}},
			"indexes_unlimited": {query: queryStatUserIndexes(false)},
			"indexes_top":       {query: queryStatUserIndexes(true), args: []any{r.indexes.oids()}},
			"bloat_unlimited":   {query: queryBloat(false)},
			"bloat_top":         {query: queryBloat(true), args: []any{r.tables.oids(), r.indexes.oids()}},
			"columns_unlimited": {query: queryColumnNullStats(false)},
			"columns_top":       {query: queryColumnNullStats(true), args: []any{r.tables.oids()}},
		} {
			rows, err := db.Query("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+test.query, test.args...)
			require.NoError(t, err)
			var plan strings.Builder
			for rows.Next() {
				var line string
				require.NoError(t, rows.Scan(&line))
				plan.WriteString(line)
			}
			require.NoError(t, rows.Err())
			require.NoError(t, rows.Close())
			require.NoError(t, os.WriteFile(filepath.Join(dir, name+".json"), []byte(plan.String()), 0600))
		}
	}
	// Mixed unlimited/bounded parameters must encode NULL versus an empty oid array correctly.
	c.MaxDBTables = 0
	require.NoError(t, c.collectBloatIn(c.db))
	require.NoError(t, c.collectTableStatsIn(c.db))
	c.MaxDBTables, c.MaxDBIndexes = 1, 0
	require.NoError(t, c.collectBloatIn(c.db))
	require.NoError(t, c.collectIndexStatsIn(c.db))
	// Selection state and series disappear after authoritative database discovery exclusion.
	_, err = db.Exec(`ALTER DATABASE netdata_top_secondary ALLOW_CONNECTIONS false`)
	require.NoError(t, err)
	require.NoError(t, c.refreshSecondaryDatabases(c.now()))
	assert.NotContains(t, c.secondaryDBs, "netdata_top_secondary")
	assert.NotContains(t, c.relations, secondary.db)
}

// Run against an isolated PostgreSQL cluster; this test creates a schema.
func TestColumnStatisticsPostgreSQL(t *testing.T) {
	dsn := testDSN(t, testDSNEnv)
	ctx := context.Background()
	c := New()
	c.DSN = dsn
	c.MaxDBTables, c.MaxDBIndexes = 0, 0
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })
	db, err := c.openPrimaryConnection()
	require.NoError(t, err)
	c.db = db
	// A legacy inheritance parent has pg_stats rows with and without its children; PostgreSQL 17
	// stores the default statistics target as NULL.
	_, err = db.Exec(`DROP SCHEMA IF EXISTS netdata_columns CASCADE; CREATE SCHEMA netdata_columns;
CREATE TABLE netdata_columns.parent(id int, empty text);
CREATE TABLE netdata_columns.child() INHERITS (netdata_columns.parent);
INSERT INTO netdata_columns.parent(id) SELECT generate_series(1, 300);
INSERT INTO netdata_columns.child(id) SELECT generate_series(1, 300);
ANALYZE netdata_columns.parent; ANALYZE netdata_columns.child`)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = db.Exec(`DROP SCHEMA IF EXISTS netdata_columns CASCADE`) })
	var dbname string
	require.NoError(t, db.QueryRow(`SELECT current_database()`).Scan(&dbname))
	require.NoError(t, c.collectTableStatsIn(db))
	require.NoError(t, c.collectNullColumnsIn(db))
	for _, table := range []string{"parent", "child"} {
		m := c.mx.tables[tableKey{db: dbname, schema: "netdata_columns", name: table}]
		require.NotNil(t, m, table)
		require.NotNil(t, m.nullColumns, table)
		assert.Equal(t, int64(1), *m.nullColumns, table)
	}
}

func selectedNames(s relationSelection) []string {
	var names []string
	for _, row := range s.selected {
		names = append(names, row.name)
	}
	slices.Sort(names)
	return names
}
