// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssqlfunc

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// madeUpQueryStore reads tables of the test instead of the Query Store views, so that a test can choose the runs.
type madeUpQueryStore struct {
	*sql.DB
}

func (m madeUpQueryStore) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return m.DB.QueryContext(ctx, strings.ReplaceAll(query, "sys.query_store_", "dbo.query_store_"), args...)
}

// Creates a database and drops it. Run with MSSQL_DSN of a login that may create it and
// go test -tags=integration -run TestIntegration_PlanHistorySQL.
func TestIntegration_PlanHistorySQL(t *testing.T) {
	// runs are the runs of one plan in one interval, in milliseconds since the start of the interval.
	type runs struct {
		plan         string
		interval     int
		first, last  int // when the first and the last run ended
		lastDuration float64
		count        int
		duration     float64 // average
	}
	type query struct {
		runs []runs
		want []string // rows in the order of Extra Time
	}
	queries := map[string]query{
		"return within a window": {
			runs: []runs{
				{"A", 1, 60000, 300000, 120000, 2, 60001},
				// A slower overlapping run in another stats row finished later but started before B.
				{"A", 1, 330000, 330000, 240000, 1, 240000},
				{"B", 1, 120000, 120000, 1, 1, 1},
			},
			want: []string{
				"A > B, 1 times, 0 runs -, 1 runs 1.00 ms, extra -, mixed",
				"B > A, 1 times, 1 runs 1.00 ms, 0 runs -, extra -, mixed",
			},
		},
		"one change within an interval": {
			runs: []runs{
				{"A", 1, 0, 100, 2, 3, 2},
				{"B", 1, 200, 300, 10, 5, 10},
			},
			want: []string{"A > B, 1 times, 3 runs 2.00 ms, 5 runs 10.00 ms, extra 40.00"},
		},
		"a slow new plan runs less often": {
			runs: []runs{
				{"A", 1, 0, 3000, 1, 2400, 1},
				{"B", 1, 3100, 9000, 100, 50, 100},
			},
			want: []string{"A > B, 1 times, 2400 runs 1.00 ms, 50 runs 100.00 ms, extra 4950.00"},
		},
		"a run with the old plan ends after the change": {
			runs: []runs{
				{"A", 1, 0, 250, 100, 1000, 2},
				{"B", 1, 200, 900, 10, 5, 10},
			},
			want: []string{"A > B, 1 times, 1000 runs 2.00 ms, 5 runs 10.00 ms, extra 40.00"},
		},
		"the old plan comes back within an interval": {
			runs: []runs{
				{"A", 1, 0, 800, 1, 6, 1},
				{"B", 1, 457, 483, 10, 3, 10},
			},
			want: []string{
				"A > B, 1 times, 0 runs -, 3 runs 10.00 ms, extra -, mixed",
				"B > A, 1 times, 3 runs 10.00 ms, 0 runs -, extra -, mixed",
			},
		},
		"the old plan comes back and stays": {
			runs: []runs{
				{"A", 1, 0, 800, 1, 100, 1},
				{"A", 2, 0, 800, 1, 6, 50},
				{"B", 2, 457, 483, 10, 3, 10},
				{"A", 3, 0, 800, 1, 100, 2},
			},
			want: []string{
				"A > B, 1 times, 100 runs 1.00 ms, 3 runs 10.00 ms, extra 27.00, mixed",
				"B > A, 1 times, 3 runs 10.00 ms, 100 runs 2.00 ms, extra -800.00, mixed",
			},
		},
		"one run with the old plan after the change": {
			runs: []runs{
				{"A", 1, 0, 800, 1, 100, 1},
				{"A", 2, 0, 250, 1, 21, 1},
				{"B", 2, 200, 900, 10, 5, 10},
				{"B", 3, 0, 800, 10, 100, 10},
			},
			want: []string{
				"A > B, 2 times, 100 runs 1.00 ms, 100 runs 10.00 ms, extra 900.00, mixed",
				"B > A, 1 times, 0 runs -, 0 runs -, extra -, mixed",
			},
		},
		"both plans come back within an interval": {
			runs: []runs{
				{"A", 1, 0, 500, 1, 50, 1},
				{"B", 1, 100, 900, 10, 50, 10},
			},
			want: []string{
				"A > B, 2 times, 0 runs -, 0 runs -, extra -, mixed",
				"B > A, 1 times, 0 runs -, 0 runs -, extra -, mixed",
			},
		},
		"extra time agrees with the averages": {
			runs: []runs{
				{"A", 1, 0, 100, 1, 100, 1},
				{"B", 2, 0, 0, 10, 1, 10},
				{"A", 3, 0, 0, 100, 1, 100},
				{"B", 4, 0, 100, 10, 100, 10},
			},
			want: []string{
				"A > B, 2 times, 101 runs 1.98 ms, 101 runs 10.00 ms, extra 810.00",
				"B > A, 1 times, 1 runs 10.00 ms, 1 runs 100.00 ms, extra 90.00",
			},
		},
		"a run of 30 days": {
			runs: []runs{
				{"A", 1, 0, 100, 1, 2, 1},
				{"B", 1, 200, 300, 30 * 24 * 3600 * 1000, 2, 3},
			},
			want: []string{"A > B, 1 times, 2 runs 1.00 ms, 2 runs 3.00 ms, extra 4.00"},
		},
		"a change before the timeframe": {
			runs: []runs{
				{"A", -2, 0, 100, 1, 1, 1},
				{"B", -1, 0, 100, 1, 1, 9},
				{"B", 1, 0, 100, 1, 1, 9},
			},
		},
	}

	// The relative IDs do not tell us whether the old plan ran again.
	for _, plans := range []string{"AB", "BA"} {
		old, next := plans[:1], plans[1:]
		for _, duration := range []float64{1.5, 1, 0.999} {
			q := query{runs: []runs{
				{old, 1, 100, 201, duration, 2, 2},
				{next, 1, 200, 501, 1, 5, 10},
			}}
			if duration >= 1 {
				q.want = []string{old + " > " + next + ", 1 times, 2 runs 2.00 ms, 5 runs 10.00 ms, extra 40.00"}
			} else {
				q.want = []string{
					old + " > " + next + ", 2 times, 0 runs -, 0 runs -, extra -, mixed",
					next + " > " + old + ", 1 times, 0 runs -, 0 runs -, extra -, mixed",
				}
			}
			queries[fmt.Sprintf("%s last duration %g ms", plans, duration)] = q
		}
	}

	admin, err := sql.Open("sqlserver", getDSN(t))
	require.NoError(t, err)
	defer admin.Close()
	database := fmt.Sprintf("nd_made_up_%d", time.Now().UnixNano())
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := admin.ExecContext(t.Context(), "USE "+database+"; "+statement, args...)
		require.NoError(t, err)
	}
	_, err = admin.ExecContext(t.Context(), "CREATE DATABASE "+database)
	require.NoError(t, err)
	defer func() {
		_, err := admin.ExecContext(
			context.Background(),
			"USE master; ALTER DATABASE "+database+" SET SINGLE_USER WITH ROLLBACK IMMEDIATE; DROP DATABASE "+database,
		)
		assert.NoError(t, err)
	}()
	exec(`
CREATE TABLE dbo.query_store_query_text (query_text_id BIGINT, query_sql_text NVARCHAR(MAX));
CREATE TABLE dbo.query_store_query (query_id BIGINT, query_text_id BIGINT, query_hash BINARY(8), object_id BIGINT);
CREATE TABLE dbo.query_store_plan (
  plan_id BIGINT, query_id BIGINT, plan_group_id BIGINT, query_plan_hash BINARY(8), is_forced_plan BIT,
  force_failure_count BIGINT, last_force_failure_reason_desc NVARCHAR(128), initial_compile_start_time DATETIMEOFFSET);
CREATE TABLE dbo.query_store_runtime_stats (
  plan_id BIGINT, runtime_stats_interval_id BIGINT, first_execution_time DATETIMEOFFSET, last_execution_time DATETIMEOFFSET,
  count_executions BIGINT, avg_duration FLOAT, last_duration BIGINT, avg_cpu_time FLOAT, avg_logical_io_reads FLOAT,
  avg_rowcount FLOAT);`)
	start := time.Now().UTC().Truncate(time.Hour)
	var id int64
	shapes := make(map[string]string)
	for name, q := range queries {
		id += 10
		exec("INSERT dbo.query_store_query_text VALUES (@p1, @p2)", id, name)
		exec("INSERT dbo.query_store_query VALUES (@p1, @p1, 0x01, 0)", id)
		for offset, plan := range []string{"A", "B"} {
			exec(
				`INSERT dbo.query_store_plan VALUES (@p1, @p2, 0, CONVERT(BINARY(8), @p1), 0, 0, N'NONE', SYSDATETIMEOFFSET())`,
				id+int64(offset),
				id,
			)
			shapes[fmt.Sprintf("0x%016X", id+int64(offset))] = plan
		}
		for _, r := range q.runs {
			plan := id + int64(strings.Index("AB", r.plan))
			at := func(milliseconds int) time.Time {
				return start.Add(time.Duration(r.interval)*time.Hour + time.Duration(milliseconds)*time.Millisecond)
			}
			exec("INSERT dbo.query_store_runtime_stats VALUES (@p1, @p2, @p3, @p4, @p5, @p6, @p7, 1, 1, 1)",
				plan, r.interval, at(r.first), at(r.last), r.count, r.duration*1000, int64(r.lastDuration*1000))
		}
	}
	reader := planHistoryReader{
		queryStoreReader: &queryStoreReader{
			store: &queryStore{
				deps: &testDeps{
					db: madeUpQueryStore{admin},
				},
			},
			databases: []queryStoreDatabase{
				{
					name:   database,
					prefix: databasePrefix(database),
				},
			},
		},
	}

	changes, err := reader.read(t.Context(), planHistoryQuery{
		after:  start,
		before: start.Add(10 * time.Hour),
	}, 100)

	require.NoError(t, err)
	got := make(map[string][]string)
	value := func(format string, v sql.Null[float64]) string {
		if !v.Valid {
			return "-"
		}
		return fmt.Sprintf(format, v.V)
	}
	for _, c := range changes {
		text := fmt.Sprintf(
			"%s > %s, %d times, %d runs %s, %d runs %s, extra %s",
			shapes[c.old.shape],
			shapes[c.new.shape],
			c.changes,
			c.old.runs,
			value("%.2f ms", c.old.duration),
			c.new.runs,
			value("%.2f ms", c.new.duration),
			value("%.2f", c.extra),
		)
		if c.mixed {
			text += ", mixed"
		}
		got[c.query.display()] = append(got[c.query.display()], text)
	}
	for name, q := range queries {
		t.Run(name, func(t *testing.T) {
			assert.ElementsMatch(t, q.want, got[name])
		})
	}
	t.Run("a return is dated and filtered by completion", func(t *testing.T) {
		end := start.Add(time.Hour + 5*time.Minute)
		for name, window := range map[string]planHistoryQuery{
			"inclusive start": {after: end, before: end.Add(time.Minute)},
			"exclusive end":   {after: end.Add(-2 * time.Minute), before: end},
		} {
			t.Run(name, func(t *testing.T) {
				window.sort = planHistoryLastChange
				found, err := reader.read(t.Context(), window, 100)
				require.NoError(t, err)
				if window.before.Equal(end) {
					assert.Empty(t, found)
					return
				}
				require.Len(t, found, 1)
				assert.Equal(t, "return within a window", found[0].query.display())
				assert.Equal(t, "A", shapes[found[0].new.shape])
				assert.Equal(t, end.UnixMilli(), found[0].last)
			})
		}
	})
	ranked := true
	for _, c := range changes {
		assert.True(t, ranked || !c.extra.Valid, "rows without Extra Time come last")
		ranked = ranked && c.extra.Valid
	}
}
