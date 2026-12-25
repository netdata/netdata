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
	// The first and the third plan of each query have the same operators.
	exec(`
CREATE TABLE dbo.query_store_query_text (query_text_id BIGINT, query_sql_text NVARCHAR(MAX));
CREATE TABLE dbo.query_store_query (query_id BIGINT, query_text_id BIGINT, query_hash BINARY(8), object_id BIGINT);
CREATE TABLE dbo.query_store_plan (
  plan_id BIGINT, query_id BIGINT, plan_group_id BIGINT, query_plan_hash BINARY(8), is_forced_plan BIT,
  force_failure_count BIGINT, last_force_failure_reason_desc NVARCHAR(128), initial_compile_start_time DATETIMEOFFSET);
CREATE TABLE dbo.query_store_runtime_stats (
  plan_id BIGINT, runtime_stats_interval_id BIGINT,
  first_execution_time DATETIMEOFFSET, last_execution_time DATETIMEOFFSET,
  count_executions BIGINT, avg_duration FLOAT, last_duration BIGINT, max_duration BIGINT, avg_cpu_time FLOAT,
  avg_logical_io_reads FLOAT, avg_rowcount FLOAT);
INSERT dbo.query_store_query_text
VALUES (10, N'several rows'), (20, N'equal times'), (30, N'100 ns later'), (40, N'long run'), (50, N'same operators'),
       (60, N'late fragment'), (70, N'previous use'), (80, N'old run alone'),
       (90, N'new plan continues'), (100, N'same interval');
INSERT dbo.query_store_query SELECT query_text_id, query_text_id, query_text_id, 0 FROM dbo.query_store_query_text;
INSERT dbo.query_store_plan
SELECT query_id + n, query_id, 0, CONVERT(BINARY(8), CASE WHEN n = 2 THEN 11 ELSE 10 END), 0, 0, N'NONE', SYSDATETIMEOFFSET()
FROM dbo.query_store_query CROSS JOIN (VALUES (1), (2), (3)) AS numbers (n);`)

	const ms, day = time.Millisecond, 24 * time.Hour
	const boundary = time.Hour
	start := time.Now().UTC().Truncate(time.Hour).In(time.FixedZone("", 2*3600))
	for _, r := range []struct {
		plan            int64
		first, last     time.Duration // when the first and the last run ended, relative to the start of the timeframe
		runs            int
		average         time.Duration
		latest, longest time.Duration // how long the last and the longest run took
	}{
		// A slower run in another row ended later, but it started before the run with plan 12 ended.
		{11, 1 * time.Minute, 5 * time.Minute, 2, 2 * ms, 2 * ms, 2 * ms},
		{13, 6 * time.Minute, 6 * time.Minute, 1, 5 * time.Minute, 5 * time.Minute, 5 * time.Minute},
		{12, 2 * time.Minute, 2 * time.Minute, 4, 1 * ms, 1 * ms, 1 * ms},
		// The last run with plan 21 started exactly when the first one with plan 22 ended.
		{21, 100 * ms, 201 * ms, 2, 2 * ms, 1 * ms, 2 * ms},
		{22, 200 * ms, 501 * ms, 5, 10 * ms, 1 * ms, 10 * ms},
		// The last run with plan 31 started 100 ns after the first one with plan 32 ended, the precision of the times.
		{31, 100 * ms, 201*ms + 100, 2, 2 * ms, 1 * ms, 2 * ms},
		{32, 200 * ms, 300 * ms, 5, 10 * ms, 1 * ms, 10 * ms},
		{41, 0, 100 * ms, 2, 1 * ms, 1000 * day, 1000 * day},
		{42, 200 * ms, 300 * ms, 2, 3 * ms, 1 * ms, 3 * ms},
		{51, 100 * ms, 100 * ms, 2, 1 * ms, 1 * ms, 1 * ms},
		{53, 200 * ms, 200 * ms, 2, 3 * ms, 3 * ms, 3 * ms},
		// In the new interval a slow old run ends after plan 61 has already come back.
		{61, -2 * time.Second, -2 * time.Second, 1, ms, ms, ms},
		{62, -time.Second, -time.Second, 1, ms, ms, ms},
		{61, 100 * ms, 2 * time.Second, 2, ms, ms, ms},
		{61, 200 * ms, 200 * ms, 1, 1500 * ms, 1500 * ms, 1500 * ms},
		// The earlier use of 72 has a late completion. The next one is still running at +10 ms.
		{72, -9 * ms, -2 * ms, 2, 3500 * time.Microsecond, 6 * ms, 6 * ms},
		{71, -4 * ms, -4 * ms, 1, ms, ms, ms},
		{72, 15 * ms, 15 * ms, 1, 14 * ms, 14 * ms, 14 * ms},
		{71, 11 * ms, 11 * ms, 1, ms, ms, ms},
		// The same overlap on either side of a boundary, with and without further new runs.
		{81, boundary - 1000*ms, boundary - 1000*ms, 1, ms, ms, ms},
		{82, boundary - 100*ms, boundary - 50*ms, 5, 10 * ms, 10 * ms, 10 * ms},
		{81, boundary + 50*ms, boundary + 50*ms, 1, 200 * ms, 200 * ms, 200 * ms},
		{91, boundary - 1000*ms, boundary - 1000*ms, 1, ms, ms, ms},
		{92, boundary - 100*ms, boundary - 50*ms, 5, 10 * ms, 10 * ms, 10 * ms},
		{91, boundary + 50*ms, boundary + 50*ms, 1, 200 * ms, 200 * ms, 200 * ms},
		{92, boundary + 100*ms, boundary + 150*ms, 5, 10 * ms, 10 * ms, 10 * ms},
		{101, 1000 * ms, 2050 * ms, 2, 100500 * time.Microsecond, 200 * ms, 200 * ms},
		{102, 1900 * ms, 1950 * ms, 5, 10 * ms, 10 * ms, 10 * ms},
	} {
		interval := 1 + int((time.Hour+r.first)/time.Hour)
		exec("INSERT dbo.query_store_runtime_stats VALUES (@p1, @p8, @p2, @p3, @p4, @p5, @p6, @p7, 1000, 2, 3)",
			r.plan, start.Add(r.first), start.Add(r.last), r.runs,
			float64(r.average.Microseconds()), r.latest.Microseconds(), r.longest.Microseconds(), interval)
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
		query: planHistoryQuery{
			after:  start,
			before: start.Add(2 * time.Hour),
			limit:  100,
		},
	}

	changes, err := reader.read(t.Context())

	require.NoError(t, err)
	type found struct {
		hash, change string
		old, new     int64 // plan IDs
		last         time.Duration
	}
	got := make(map[string][]found)
	for _, c := range changes {
		c.old.shape, c.new.shape = c.old.shape[len(c.old.shape)-1:], c.new.shape[len(c.new.shape)-1:]
		text := c.query.display()
		got[text] = append(got[text], found{
			hash:   c.hash,
			change: describePlanChange(c),
			old:    c.old.planID,
			new:    c.new.planID,
			last:   c.last.Sub(start),
		})
		assert.Equal(t, planTotals{
			runs:     c.new.runs,
			duration: c.new.duration,
			cpu:      float64(c.new.runs),
			reads:    2 * float64(c.new.runs),
			rows:     3 * float64(c.new.runs),
		}, c.new.planTotals)
	}
	assert.Equal(t, map[string][]found{
		"several rows": {
			{"0x000000000000000A", "A > B, 1 times, 0 runs -, 4 runs 1.00 ms, extra -, mixed", 13, 12, 2 * time.Minute},
			{"0x000000000000000A", "B > A, 1 times, 4 runs 1.00 ms, 0 runs -, extra -, mixed", 12, 13, 5 * time.Minute},
		},
		"equal times": {
			{"0x0000000000000014", "A > B, 1 times, 2 runs 2.00 ms, 5 runs 10.00 ms, extra 40.00", 21, 22, 200 * ms},
		},
		"100 ns later": {
			{"0x000000000000001E", "A > B, 2 times, 0 runs -, 0 runs -, extra -, mixed", 31, 32, 300 * ms},
			{"0x000000000000001E", "B > A, 1 times, 0 runs -, 0 runs -, extra -, mixed", 32, 31, 201*ms + 100},
		},
		"late fragment": {
			{"0x000000000000003C", "B > A, 1 times, 1 runs 1.00 ms, 3 runs 500.67 ms, extra 1499.00", 62, 61, 100 * ms},
		},
		"previous use": {
			{"0x0000000000000046", "A > B, 1 times, 2 runs 1.00 ms, 1 runs 14.00 ms, extra 13.00", 71, 72, 15 * ms},
		},
		"old run alone": {
			{"0x0000000000000050", "A > B, 1 times, 2 runs 100.50 ms, 5 runs 10.00 ms, extra -452.50", 81, 82, boundary - 100*ms},
		},
		"new plan continues": {
			{"0x000000000000005A", "A > B, 1 times, 2 runs 100.50 ms, 10 runs 10.00 ms, extra -905.00", 91, 92, boundary - 100*ms},
		},
		"same interval": {
			{"0x0000000000000064", "A > B, 1 times, 2 runs 100.50 ms, 5 runs 10.00 ms, extra -452.50", 101, 102, 1900 * ms},
		},
		"long run": {
			{"0x0000000000000028", "A > B, 1 times, 2 runs 1.00 ms, 2 runs 3.00 ms, extra 4.00", 41, 42, 200 * ms},
		},
	}, got)

	// Another procedure has the same query. A query with the same hash and another text is another query.
	exec(`
INSERT dbo.query_store_query_text VALUES (21, N'equal times'), (22, N'equal  times');
INSERT dbo.query_store_query VALUES (21, 21, 20, 0), (22, 22, 20, 0);
INSERT dbo.query_store_plan
SELECT query_id * 10 + n, query_id, 0, CONVERT(BINARY(8), 10 + n), 0, 0, N'NONE', SYSDATETIMEOFFSET()
FROM (VALUES (21), (22)) AS queries (query_id) CROSS JOIN (VALUES (1), (2)) AS numbers (n);`)
	for _, plan := range []int64{211, 212, 221, 222} {
		end := start.Add(time.Duration(plan%10) * time.Minute)
		exec("INSERT dbo.query_store_runtime_stats VALUES (@p1, 1, @p2, @p2, 1, 1000, 1000, 1000, 1000, 2, 3)", plan, end)
	}
	reader.query.statement = &queryStoreStatement{
		database: database,
		queryID:  21,
	}

	changes, err = reader.read(t.Context())

	require.NoError(t, err)
	var queries []int64
	for _, c := range changes {
		queries = append(queries, c.queryID)
		assert.Equal(t, "equal times", c.query.display())
	}
	assert.ElementsMatch(t, []int64{20, 21}, queries)
	assert.Len(t, planHistoryOptions(changes), 2, "All queries and one choice for the identical statements")

	// A single shortlist compares only its own texts, even if many other statements share their hash.
	shortlist, err := reader.addQueryTexts(t.Context(), madeUpQueryStore{admin}, reader.databases[0], []planChange{
		{database: database, queryID: 21},
	})
	require.NoError(t, err)
	require.Len(t, shortlist, 1)
	assert.EqualValues(t, 21, shortlist[0].statementID)

	// A shared display prefix cannot stand in for the full text in the selector.
	exec(`
UPDATE dbo.query_store_query_text
SET query_sql_text = REPLICATE(CONVERT(nvarchar(max), N'a'), 4100) + CAST(query_text_id AS nvarchar(10))
WHERE query_text_id IN (21, 22);`)
	reader.query.statement = nil
	changes, err = reader.read(t.Context())
	require.NoError(t, err)
	var selected []int64
	for _, option := range planHistoryOptions(changes)[1:] {
		id, ok := parseQueryStoreStatement(option.ID)
		require.True(t, ok)
		if id.queryID != 21 && id.queryID != 22 {
			continue
		}
		reader.query.statement = &id
		matches, err := reader.read(t.Context())
		require.NoError(t, err)
		require.Len(t, matches, 1)
		selected = append(selected, matches[0].queryID)
	}
	assert.ElementsMatch(t, []int64{21, 22}, selected)
}
