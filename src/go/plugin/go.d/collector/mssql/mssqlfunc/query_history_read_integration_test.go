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

// Runs the generated SQL on controlled rows instead of the Query Store views. Run with MSSQL_DSN and
// go test -tags=integration -run TestIntegration_QueryHistorySQL.
//
// The timeframe is from 09:05 to 11:00. Every interval is an hour, and no wait was captured in the one of 09:00.
func TestIntegration_QueryHistorySQL(t *testing.T) {
	db, err := sql.Open("sqlserver", getDSN(t))
	require.NoError(t, err)
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	at := func(clock string) time.Time {
		value, err := time.Parse(time.DateTime, "2026-01-01 "+clock)
		require.NoError(t, err)
		return value
	}
	reader := &queryHistoryReader{
		queryStoreReader: &queryStoreReader{
			store: newQueryStore(&testDeps{
				db: queryStoreFixture{
					DB:   db,
					rows: queryHistorySQLFixture,
				},
			}),
			databases: []queryStoreDatabase{
				{
					name: "shop",
				},
			},
		},
	}
	var cols []queryColumn
	for _, col := range queryHistoryColumns {
		if slices.Contains([]string{
			"query", "firstExecution", "lastExecution", "intervalStart", "intervalEnd", "calls",
			"totalTime", "totalCpu", "totalReads", "totalWait", "totalLockWait",
		}, col.id) {
			cols = append(cols, col)
		}
	}

	rows, err := reader.read(ctx, queryHistoryQuery{
		sort:   "calls",
		after:  at("09:05:00"),
		before: at("11:00:00"),
	}, cols, 100)

	require.NoError(t, err)
	got := make(map[string][]any)
	for _, row := range rows {
		got[row.values[0].(string)] = row.values[1:]
	}
	type totals struct {
		calls          int64
		elapsed, cpu   float64
		reads          int64
		wait, lockWait any
	}
	row := func(first, last, start, end string, v totals) []any {
		return []any{
			v.elapsed, v.cpu, v.lockWait, v.wait, v.reads, v.calls,
			at(last).UnixMilli(), at(first).UnixMilli(), at(start).UnixMilli(), at(end).UnixMilli(),
		}
	}
	assert.Equal(t, map[string][]any{
		"in the timeframe": row(
			"10:10:00", "10:50:00", "10:00:00", "11:00:00", totals{
				calls:    2,
				elapsed:  8,
				cpu:      4,
				reads:    20,
				wait:     100.0,
				lockWait: 70.0,
			},
		),
		"two hours long, finished in a later interval": row(
			"12:30:00", "12:30:00", "12:00:00", "13:00:00", totals{
				calls:    1,
				elapsed:  7_200_000,
				cpu:      2,
				reads:    10,
				wait:     7_190_000.0,
				lockWait: 7_190_000.0,
			},
		),
		// The later interval has 1000 more executions, of up to 5 seconds.
		"frequent": row(
			"10:00:01", "10:59:59", "10:00:00", "11:00:00", totals{
				calls:    1000,
				elapsed:  4000,
				cpu:      2000,
				reads:    10000,
				wait:     0.0,
				lockWait: 0.0,
			},
		),
		"frequent and blocked at the end": row(
			"10:15:00", "11:50:00", "10:00:00", "12:00:00", totals{
				calls:    4,
				elapsed:  1_800_008,
				cpu:      8,
				reads:    40,
				wait:     1_790_000.0,
				lockWait: 1_790_000.0,
			},
		),
		"several rows of one interval": row(
			"10:32:00", "10:40:00", "10:00:00", "11:00:00", totals{
				calls:    5,
				elapsed:  20,
				cpu:      10,
				reads:    50,
				wait:     60.0,
				lockWait: 0.0,
			},
		),
		"without waits": row(
			"10:20:00", "10:20:00", "10:00:00", "11:00:00", totals{
				calls:    1,
				elapsed:  4,
				cpu:      2,
				reads:    10,
				wait:     0.0,
				lockWait: 0.0,
			},
		),
		"no waits captured": row(
			"09:30:00", "09:30:00", "09:00:00", "10:00:00", totals{
				calls:   1,
				elapsed: 4,
				cpu:     2,
				reads:   10,
			},
		),
		"waits captured in one of two intervals": row(
			"09:30:00", "10:30:00", "09:00:00", "11:00:00", totals{
				calls:   2,
				elapsed: 8,
				cpu:     4,
				reads:   20,
				wait:    25.0,
			},
		),
		"text with two IDs": row(
			"10:05:00", "10:06:00", "10:00:00", "11:00:00", totals{
				calls:    2,
				elapsed:  8,
				cpu:      4,
				reads:    20,
				wait:     9.0,
				lockWait: 9.0,
			},
		),
		"split at the end": row(
			"11:00:10", "11:05:00", "11:00:00", "12:00:00", totals{
				calls:    2,
				elapsed:  120004,
				cpu:      4,
				reads:    20,
				wait:     300.0,
				lockWait: 100.0,
			},
		),
	}, got)
	// A persisted execution before the window and an in-memory execution inside it
	// become one row on flush. Their totals must agree on both sides of the flush.
	for _, waits := range []bool{true, false} {
		selected := slices.DeleteFunc(slices.Clone(cols), func(c queryColumn) bool {
			return !waits && c.storeColumn == queryStoreWaitColumn
		})
		rows, err := reader.read(ctx, queryHistoryQuery{
			sort:   "calls",
			after:  at("08:05:00"),
			before: at("08:10:00"),
		}, selected, 100)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		want := row("08:01:00", "08:06:00", "08:00:00", "09:00:00", totals{
			calls:    2,
			elapsed:  30014,
			cpu:      4,
			reads:    20,
			wait:     30000.0,
			lockWait: 30000.0,
		})
		if !waits {
			want = slices.Delete(want, 2, 4)
		}
		assert.Equal(t, append([]any{"split at the start"}, want...), rows[0].values)
	}
	assert.Empty(t, reader.missing)
}

// queryStoreFixture replaces the views of Query Store in a query with tables that rows defines.
type queryStoreFixture struct {
	*sql.DB
	rows string
}

func (f queryStoreFixture) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return f.DB.QueryContext(ctx, f.onTables(query), args...)
}

func (f queryStoreFixture) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return f.DB.QueryRowContext(ctx, f.onTables(query), args...)
}

func (f queryStoreFixture) onTables(query string) string {
	query = strings.NewReplacer(
		"sys.database_query_store_options", "fixture_options",
		"sys.query_store_runtime_stats_interval", "fixture_intervals",
		"sys.query_store_runtime_stats", "fixture_stats",
		"sys.query_store_wait_stats", "fixture_waits",
		"sys.query_store_query_text", "fixture_text",
		"sys.query_store_query", "fixture_queries",
		"sys.query_store_plan", "fixture_plans",
	).Replace(query)
	if ctes, ok := strings.CutPrefix(query, "WITH "); ok {
		return f.rows + ", " + ctes
	}
	return f.rows + query
}

// Every execution uses 2 ms of CPU and 10 reads. Durations are in microseconds.
const queryHistorySQLFixture = `
WITH fixture_options AS (
  SELECT 1 AS wait_stats_capture_mode
), fixture_text AS (
  SELECT * FROM (VALUES
    -- Same hash and collation, lower ID, but only executed after the selected window.
    (0, N'IN THE TIMEFRAME' COLLATE Latin1_General_100_CI_AS),
    (1, N'in the timeframe'),
    (2, N'finished before the timeframe'),
    (3, N'started after the timeframe'),
    (4, N'two hours long, finished in a later interval'),
    (5, N'frequent'),
    (6, N'frequent and blocked at the end'),
    (7, N'several rows of one interval'),
    (8, N'without waits'),
    (9, N'no waits captured'),
    (10, N'waits captured in one of two intervals'),
    (11, N'text with two IDs'),
    (12, N'text with two IDs'),
    (13, N'split at the start'),
    (14, N'split at the end')
  ) AS v(query_text_id, query_sql_text)
), fixture_queries AS (
  SELECT query_text_id AS query_id, query_text_id, CAST(CHECKSUM(query_sql_text) AS BINARY(8)) AS query_hash
  FROM fixture_text
), fixture_plans AS (
  SELECT query_id, query_id AS plan_id FROM fixture_queries
), fixture_intervals AS (
  SELECT id AS runtime_stats_interval_id,
         DATEADD(hour, id, CAST('2026-01-01T00:00:00+00:00' AS datetimeoffset)) AS start_time,
         DATEADD(hour, id + 1, CAST('2026-01-01T00:00:00+00:00' AS datetimeoffset)) AS end_time
  FROM (VALUES (8), (9), (10), (11), (12)) AS v(id)
), fixture_stats AS (
  SELECT ROW_NUMBER() OVER (ORDER BY plan_id, interval_id, first_end) AS runtime_stats_id,
         plan_id, interval_id AS runtime_stats_interval_id, execution_type,
         CAST('2026-01-01T' + first_end + '+00:00' AS datetimeoffset) AS first_execution_time,
         CAST('2026-01-01T' + last_end + '+00:00' AS datetimeoffset) AS last_execution_time,
         CAST(calls AS bigint) AS count_executions,
         CAST(avg_us AS float) AS avg_duration, CAST(max_us AS bigint) AS max_duration,
         CAST(2000 AS float) AS avg_cpu_time, CAST(10 AS float) AS avg_logical_io_reads
  FROM (VALUES
    (0, 12, 0, '12:00:01', '12:00:01', 1, 4000, 4000),
    (1, 10, 0, '10:10:00', '10:50:00', 2, 4000, 4000),
    (2, 9, 0, '09:01:00', '09:04:00', 1, 4000, 4000),
    (3, 11, 0, '11:20:00', '11:20:00', 1, 300000000, 300000000),
    (4, 12, 0, '12:30:00', '12:30:00', 1, 7200000000, 7200000000),
    (5, 10, 0, '10:00:01', '10:59:59', 1000, 4000, 5000000),
    (5, 11, 0, '11:00:00.1', '11:59:59', 1000, 4000, 5000000),
    (6, 10, 0, '10:15:00', '10:15:00', 1, 8000, 8000),
    (6, 11, 0, '11:02:00', '11:50:00', 3, 600000000, 600000000),
    (7, 10, 0, '10:32:00', '10:32:00', 1, 4000, 4000),
    (7, 10, 0, '10:33:00', '10:35:00', 2, 4000, 4000),
    (7, 10, 3, '10:40:00', '10:40:00', 2, 4000, 4000),
    (8, 10, 0, '10:20:00', '10:20:00', 1, 4000, 4000),
    (9, 9, 0, '09:30:00', '09:30:00', 1, 4000, 4000),
    (10, 9, 0, '09:30:00', '09:30:00', 1, 4000, 4000),
    (10, 10, 0, '10:30:00', '10:30:00', 1, 4000, 4000),
    (11, 10, 0, '10:05:00', '10:05:00', 1, 4000, 4000),
    (12, 10, 0, '10:06:00', '10:06:00', 1, 4000, 4000),
    (13, 8, 0, '08:01:00', '08:01:00', 1, 30010000, 30010000),
    (13, 8, 0, '08:06:00', '08:06:00', 1, 4000, 4000),
    (13, 8, 3, '08:01:00', '08:01:00', 1, 4000, 4000),
    (14, 11, 0, '11:00:10', '11:00:10', 1, 4000, 4000),
    (14, 11, 0, '11:05:00', '11:05:00', 1, 120000000, 120000000)
  ) AS v(plan_id, interval_id, execution_type, first_end, last_end, calls, avg_us, max_us)
), fixture_waits AS (
  SELECT * FROM (VALUES
    (1, 10, 0, N'CPU', 30),
    (1, 10, 0, N'Lock', 70),
    (4, 12, 0, N'Lock', 7190000),
    (6, 11, 0, N'Lock', 1790000),
    (7, 10, 0, N'CPU', 50),
    (7, 10, 3, N'CPU', 10),
    (10, 10, 0, N'CPU', 25),
    (12, 10, 0, N'Lock', 9),
    (13, 8, 0, N'Lock', 30000),
    (13, 8, 3, N'Lock', 2),
    (14, 11, 0, N'Lock', 100),
    (14, 11, 0, N'CPU', 200)
  ) AS v(plan_id, runtime_stats_interval_id, execution_type, wait_category_desc, total_query_wait_time_ms)
)
`
