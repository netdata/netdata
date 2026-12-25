// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssqlfunc

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests execute the generated SQL, replacing only its external data sources with
// controlled rows. SQLmock cannot validate aggregation, window ordering or unit conversion.
// Run with MSSQL_DSN and go test -tags=integration -run TestIntegration_TopQueriesSQL.
func TestIntegration_TopQueriesSQL(t *testing.T) {
	db, err := sql.Open("sqlserver", getDSN(t))
	require.NoError(t, err)
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	require.NoError(t, db.PingContext(ctx))

	wanted := map[string]any{
		"queryHash": "0x1122334455667788", "query": "SELECT value FROM sample",
		"calls": 4, "totalTime": 930, "totalCpu": 412, "totalReads": 160,
		"avgTime": 232.5, "lastTime": 10, "minTime": 5, "maxTime": 900,
		"avgCpu": 103, "lastCpu": 4,
		"avgReads": 40,
		"avgRows":  4.75, "lastRows": 3,
		"avgDop": 2.75, "lastDop": 3,
	}
	check := func(t *testing.T, cols []queryColumn, values []any) {
		t.Helper()
		for i, col := range cols {
			if text, ok := wanted[col.id].(string); ok {
				assert.Equal(t, text, values[i])
				continue
			}
			assert.InDelta(t, wanted[col.id], values[i], 0.00001, col.id)
		}
	}
	columns := func() []queryColumn {
		return slices.DeleteFunc(slices.Clone(queryColumns), func(c queryColumn) bool { return wanted[c.id] == nil })
	}

	t.Run("plan cache", func(t *testing.T) {
		cache := newPlanCache(&testDeps{
			db: planCacheFixture{
				DB: db,
			},
		})

		rows, err := cache.read(ctx, columns(), "totalTime", 0, 10)

		require.NoError(t, err)
		require.Len(t, rows, 1)
		check(t, columns(), rows[0].values)
	})

	t.Run("Query Store", func(t *testing.T) {
		wanted["stdevTime"], wanted["stdevRows"] = 385.39688, 3.15238
		reader := &queryHistoryReader{
			queryStoreReader: &queryStoreReader{
				store: newQueryStore(&testDeps{
					db: queryStoreFixture{
						DB:   db,
						rows: topQueriesQueryStoreSQLFixture,
					},
				}),
				databases: []queryStoreDatabase{
					{
						name: "shop",
					},
				},
			},
		}

		rows, err := reader.read(ctx, queryHistoryQuery{
			sort:   "totalTime",
			after:  time.Unix(0, 0),
			before: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		}, columns(), 10)

		require.NoError(t, err)
		require.Len(t, rows, 1)
		check(t, columns(), rows[0].values)
	})
}

type planCacheFixture struct {
	*sql.DB
}

func (f planCacheFixture) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	query = strings.NewReplacer(
		"sys.dm_exec_query_stats", "fixture_stats",
		"sys.dm_exec_sql_text(qs.sql_handle)",
		"(SELECT text, dbid FROM fixture_text WHERE sql_handle = qs.sql_handle)",
	).Replace(query)
	return f.DB.QueryContext(ctx, topQueriesPlanCacheSQLFixture+query, args...)
}

// The latest row has smaller last values but three executions. Totals must include both
// rows; averages must be weighted by execution count; last values must select only the latest;
// deviations must include the distance between the averages of the rows.
const topQueriesPlanCacheSQLFixture = `
WITH fixture_stats AS (
  SELECT CAST(0x1122334455667788 AS binary(8)) AS query_hash,
         CAST(0x01 AS varbinary(64)) AS sql_handle, CAST(0x01 AS varbinary(64)) AS plan_handle,
         DATALENGTH(N'/*😀*/ ') AS statement_start_offset, -1 AS statement_end_offset,
         CAST('2026-01-01T10:00:00' AS datetime) AS last_execution_time,
         CAST(1 AS bigint) AS execution_count,
         CAST(900000 AS bigint) AS total_elapsed_time, CAST(900000 AS bigint) AS last_elapsed_time,
         CAST(900000 AS bigint) AS min_elapsed_time, CAST(900000 AS bigint) AS max_elapsed_time,
         CAST(400000 AS bigint) AS total_worker_time, CAST(400000 AS bigint) AS last_worker_time,
         CAST(100 AS bigint) AS total_logical_reads,
         CAST(10 AS bigint) AS total_rows, CAST(10 AS bigint) AS last_rows,
         CAST(2 AS bigint) AS total_dop, CAST(2 AS bigint) AS last_dop
  UNION ALL
  SELECT 0x1122334455667788, 0x01, 0x02, DATALENGTH(N'/*😀*/ '), -1, '2026-01-01T11:00:00',
         3, 30000, 10000, 5000, 15000, 12000, 4000, 60, 9, 3, 9, 3
  UNION ALL
  -- A newer system-database row must be excluded before ranking or aggregation.
  SELECT 0x1122334455667788, 0x02, 0x03, 0, -1, '2026-01-01T12:00:00',
         1, 800000, 800000, 800000, 800000, 300000, 300000, 80, 8, 8, 8, 8
), fixture_text AS (
  SELECT CAST(0x01 AS varbinary(64)) AS sql_handle,
         CAST(N'/*😀*/ SELECT value FROM sample' AS nvarchar(max)) COLLATE Latin1_General_100_CI_AS_SC AS text, CAST(NULL AS smallint) AS dbid
  UNION ALL
  SELECT 0x02, 'SELECT value FROM sample', 1
)
`

const topQueriesQueryStoreSQLFixture = `
WITH fixture_queries AS (
  SELECT 1 AS query_id, CAST(0x1122334455667788 AS binary(8)) AS query_hash, 1 AS query_text_id
  UNION ALL SELECT 2, 0x1122334455667788, 2
), fixture_text AS (
  SELECT 1 AS query_text_id, CAST('SELECT value FROM sample' AS nvarchar(max)) AS query_sql_text
  -- Equal text under different IDs must still aggregate as one query pattern.
  UNION ALL SELECT 2, 'SELECT value FROM sample'
), fixture_plans AS (
  SELECT 1 AS query_id, 1 AS plan_id UNION ALL SELECT 2, 2
), fixture_intervals AS (
  SELECT 1 AS runtime_stats_interval_id, CAST('2026-01-01T00:00:00+00:00' AS datetimeoffset) AS start_time,
         CAST('2026-01-02T00:00:00+00:00' AS datetimeoffset) AS end_time
), fixture_stats AS (
  SELECT 1 AS plan_id, 1 AS runtime_stats_id, 1 AS runtime_stats_interval_id, 0 AS execution_type,
         CAST('2026-01-01T10:00:00+00:00' AS datetimeoffset) AS first_execution_time,
         CAST('2026-01-01T10:00:00+00:00' AS datetimeoffset) AS last_execution_time,
         CAST(1 AS bigint) AS count_executions,
         CAST(900000 AS float) AS avg_duration, CAST(900000 AS bigint) AS last_duration,
         CAST(900000 AS bigint) AS min_duration, CAST(900000 AS bigint) AS max_duration, CAST(0 AS float) AS stdev_duration,
         CAST(400000 AS float) AS avg_cpu_time, CAST(400000 AS bigint) AS last_cpu_time,
         CAST(100 AS float) AS avg_logical_io_reads,
         CAST(10 AS float) AS avg_rowcount, CAST(10 AS bigint) AS last_rowcount, CAST(0 AS float) AS stdev_rowcount,
         CAST(2 AS float) AS avg_dop, CAST(2 AS bigint) AS last_dop
  UNION ALL
  SELECT 2, 2, 1, 0, '2026-01-01T10:30:00+00:00', '2026-01-01T11:00:00+00:00',
         3, 10000, 10000, 5000, 15000, 4000, 4000, 4000, 20, 3, 3, 1, 3, 3
)
`
