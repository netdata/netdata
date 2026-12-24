// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc/internal/showplan"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const (
	// planHistoryTextTime and planHistoryTextBytes limit the plans that a response has for the comparison.
	planHistoryTextTime  = 5 * time.Second
	planHistoryTextBytes = 2 << 20
	planHistoryTextBatch = 50
	planHistoryOperators = 300 // of one plan
)

type planHistoryQuery struct {
	sort          string // empty selects the default
	after, before time.Time
}

// planHistoryReader answers one request.
type planHistoryReader struct {
	*queryStoreReader
}

// planUse sums up the runs of a query while it used one plan. There are no averages without runs.
type planUse struct {
	shape    string
	planID   int64
	runs     int64
	duration sql.Null[float64] // average per run, in milliseconds
	cpu      sql.Null[float64]
	reads    sql.Null[float64]
	rows     sql.Null[float64]
	text     string // operators, to compare them. Empty when they were not read.
}

// planChange is one or more changes of a query from one plan to another.
type planChange struct {
	database  queryStoreDatabase
	queryID   int64
	hash      string
	query     string
	procedure string
	changes   int64
	last      int64 // milliseconds since 1970
	extra     sql.Null[float64]
	mixed     bool // Some runs are not counted, because they can be from before or after a change.
	old, new  planUse
}

// read returns the plan changes in all databases, those with the highest values of the sort column first.
func (r *planHistoryReader) read(ctx context.Context, query planHistoryQuery, limit int) ([]planChange, error) {
	compare := func(a, b planChange) int {
		switch {
		case a.extra.Valid && b.extra.Valid:
			return cmp.Compare(b.extra.V, a.extra.V)
		case a.extra.Valid:
			return -1
		case b.extra.Valid:
			return 1
		}
		return 0
	}
	if query.sort == planHistoryLastChange {
		compare = func(a, b planChange) int { return cmp.Compare(b.last, a.last) }
	}
	var changes []planChange
	for _, db := range slices.Clone(r.databases) {
		found, err := r.readDatabase(ctx, db, query, limit)
		if err != nil {
			if err := r.drop(ctx, db, err); err != nil {
				return nil, err
			}
			continue
		}
		changes = append(changes, found...)
		slices.SortStableFunc(changes, compare)
		changes = changes[:min(len(changes), limit)]
	}
	return changes, nil
}

func (r *planHistoryReader) readDatabase(
	ctx context.Context,
	db queryStoreDatabase,
	query planHistoryQuery,
	limit int,
) ([]planChange, error) {
	rows, err := r.store.deps.DB().QueryContext(
		ctx,
		planHistorySQL(db, query.sort, limit),
		sql.Named("after", query.after),
		sql.Named("before", query.before),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var changes []planChange
	for rows.Next() {
		c := planChange{
			database: db,
		}
		if err := rows.Scan(
			&c.queryID, &c.hash, &c.query, &c.procedure, &c.changes, &c.last, &c.extra, &c.mixed,
			&c.old.shape, &c.old.planID, &c.old.runs, &c.old.duration, &c.old.cpu, &c.old.reads, &c.old.rows,
			&c.new.shape, &c.new.planID, &c.new.runs, &c.new.duration, &c.new.cpu, &c.new.reads, &c.new.rows,
		); err != nil {
			return nil, err
		}
		c.query = strmutil.TruncateText(c.query, maxQueryTextLength)
		changes = append(changes, c)
	}
	return changes, rows.Err()
}

// planHistorySQL finds the plan changes of one database. Query Store has no record of a change, only the runs of each
// plan per interval (1 hour by default). Ordered by interval and first run, they show when another plan came into use,
// also when both plans ran in the same interval. A plan with fewer runs than the other can be the new one: it may run
// less often because it is slow.
//
// A plan came back within an interval when its last run started after the first run of another plan had ended. So each
// plan has two points in an interval, its first run and the start of its last run. It is not enough that the last run
// ended later: when a plan changes on a busy server, some runs with the old plan are still under way. Nothing tells how
// many runs were before and after another plan's, so the runs of a plan that came back count for neither side.
//
// The statistics of a change cover the whole uninterrupted use of both plans, not only the part inside the timeframe.
func planHistorySQL(db queryStoreDatabase, sortColumn string, limit int) string {
	order := "extra"
	if sortColumn == planHistoryLastChange {
		order = "last_change"
	}
	return fmt.Sprintf(`
SELECT c.query_id, CONVERT(VARCHAR(18), q.query_hash, 1), LEFT(t.query_sql_text, %[2]d),
  COALESCE(s.name + N'.' + o.name, N''),
  c.changes, %[4]s, c.extra / 1000.0, c.mixed,
  c.old_shape, c.old_plan_id, c.old_runs, c.old_duration / NULLIF(c.old_runs, 0) / 1000.0,
  c.old_cpu / NULLIF(c.old_runs, 0) / 1000.0, c.old_reads / NULLIF(c.old_runs, 0),
  c.old_row_count / NULLIF(c.old_runs, 0),
  c.shape, c.plan_id, c.runs, c.duration / NULLIF(c.runs, 0) / 1000.0, c.cpu / NULLIF(c.runs, 0) / 1000.0,
  c.reads / NULLIF(c.runs, 0), c.row_count / NULLIF(c.runs, 0)
FROM (
  SELECT TOP %[3]d query_id, old_shape, shape, COUNT(*) AS changes, MAX(first_run) AS last_change,
         CASE WHEN SUM(runs) > 0 THEN SUM(duration) - SUM(old_duration) / NULLIF(SUM(old_runs), 0) * SUM(runs) END AS extra,
         MAX(CASE WHEN old_mixed = 1 THEN 1 ELSE mixed END) AS mixed,
         MAX(old_plan_id) AS old_plan_id, SUM(old_runs) AS old_runs, SUM(old_duration) AS old_duration,
         SUM(old_cpu) AS old_cpu, SUM(old_reads) AS old_reads, SUM(old_row_count) AS old_row_count,
         MAX(plan_id) AS plan_id, SUM(runs) AS runs, SUM(duration) AS duration,
         SUM(cpu) AS cpu, SUM(reads) AS reads, SUM(row_count) AS row_count
  FROM (
    SELECT query_id, shape, plan_id, first_run, mixed, runs, duration, cpu, reads, row_count,
           LAG(shape) OVER (PARTITION BY query_id ORDER BY use_number) AS old_shape,
           LAG(plan_id) OVER (PARTITION BY query_id ORDER BY use_number) AS old_plan_id,
           LAG(mixed) OVER (PARTITION BY query_id ORDER BY use_number) AS old_mixed,
           LAG(runs) OVER (PARTITION BY query_id ORDER BY use_number) AS old_runs,
           LAG(duration) OVER (PARTITION BY query_id ORDER BY use_number) AS old_duration,
           LAG(cpu) OVER (PARTITION BY query_id ORDER BY use_number) AS old_cpu,
           LAG(reads) OVER (PARTITION BY query_id ORDER BY use_number) AS old_reads,
           LAG(row_count) OVER (PARTITION BY query_id ORDER BY use_number) AS old_row_count
    FROM (
      SELECT query_id, shape, use_number, MAX(plan_id) AS plan_id, MIN(at) AS first_run, MAX(mixed) AS mixed,
             SUM(runs * counted) AS runs, SUM(duration * counted) AS duration, SUM(cpu * counted) AS cpu,
             SUM(reads * counted) AS reads, SUM(row_count * counted) AS row_count
      FROM (
        SELECT points.*, 1 - same_plan AS mixed, CASE WHEN point = 1 THEN same_plan ELSE 0 END AS counted,
               SUM(starts) OVER (
                 PARTITION BY query_id ORDER BY interval_id, at, plan_id, point ROWS UNBOUNDED PRECEDING
               ) AS use_number
        FROM (
          SELECT points.*,
                 CASE WHEN shape = LAG(shape) OVER (PARTITION BY query_id ORDER BY interval_id, at, plan_id, point)
                      THEN 0 ELSE 1 END AS starts,
                 -- 1 when the two points of a plan in an interval follow each other
                 CASE WHEN shape = CASE point
                        WHEN 1 THEN LEAD(shape) OVER (PARTITION BY query_id ORDER BY interval_id, at, plan_id, point)
                        ELSE LAG(shape) OVER (PARTITION BY query_id ORDER BY interval_id, at, plan_id, point)
                      END THEN 1 ELSE 0 END AS same_plan
          FROM (
            SELECT used.*, points.point, points.at
            FROM (
              SELECT p.query_id, p.shape, rs.runtime_stats_interval_id AS interval_id, MAX(p.plan_id) AS plan_id,
                     MIN(rs.first_execution_time) AS first_run,
                     -- Seconds first, because DATEADD takes no more than 24 days in milliseconds.
                     MAX(DATEADD(MILLISECOND, -(rs.last_duration / 1000 %% 1000),
                                 DATEADD(SECOND, -rs.last_duration / 1000000, rs.last_execution_time))) AS last_run,
                     SUM(rs.count_executions) AS runs,
                     SUM(rs.avg_duration * rs.count_executions) AS duration,
                     SUM(rs.avg_cpu_time * rs.count_executions) AS cpu,
                     SUM(rs.avg_logical_io_reads * rs.count_executions) AS reads,
                     SUM(rs.avg_rowcount * rs.count_executions) AS row_count
              FROM (%[5]s) AS p
              JOIN %[1]ssys.query_store_runtime_stats rs ON rs.plan_id = p.plan_id
              WHERE rs.count_executions > 0
              GROUP BY p.query_id, p.shape, rs.runtime_stats_interval_id
            ) AS used
            CROSS APPLY (
              VALUES (1, first_run), (2, CASE WHEN last_run > first_run THEN last_run ELSE first_run END)
            ) AS points(point, at)
          ) AS points
        ) AS points
      ) AS points
      GROUP BY query_id, shape, use_number
    ) AS uses
  ) AS uses
  WHERE old_shape IS NOT NULL AND first_run >= @after AND first_run < @before
  GROUP BY query_id, old_shape, shape
  ORDER BY %[6]s DESC
) AS c
JOIN %[1]ssys.query_store_query q ON q.query_id = c.query_id
JOIN %[1]ssys.query_store_query_text t ON t.query_text_id = q.query_text_id%[7]s
ORDER BY c.%[6]s DESC;`,
		db.prefix,
		maxQueryTextLength+1,
		limit,
		unixMilliseconds("c.last_change"),
		queryStoreShapesSQL(db, fmt.Sprintf(
			"query_id IN (SELECT query_id FROM %ssys.query_store_plan GROUP BY query_id HAVING COUNT(DISTINCT query_plan_hash) > 1)",
			db.prefix,
		)),
		order,
		fmt.Sprintf(queryStoreProcedures, db.prefix),
	)
}

// addTexts adds the operators of both plans to the changes, the first changes first, until the time or the size is used
// up. The other changes have no comparison.
func (r *planHistoryReader) addTexts(ctx context.Context, changes []planChange) error {
	ctx, cancel := halfOfTimeLeft(ctx, planHistoryTextTime)
	defer cancel()

	var errs error
	size := 0
	failed := make(map[queryStoreDatabase]bool)
	for batch := range slices.Chunk(changes, planHistoryTextBatch) {
		texts := make(map[queryStoreDatabase]map[int64]string)
		for _, db := range r.databases {
			queries := make(map[int64]string) // the query text of each plan ID
			for _, c := range batch {
				if c.database == db {
					queries[c.old.planID], queries[c.new.planID] = c.query, c.query
				}
			}
			if len(queries) == 0 || failed[db] {
				continue
			}
			operators, err := r.operators(ctx, db, queries)
			if err != nil {
				failed[db] = true
				errs = errors.Join(errs, fmt.Errorf("database %s: %w", db.name, err))
				continue
			}
			texts[db] = operators
		}
		for i := range batch {
			c := &batch[i]
			before, after := texts[c.database][c.old.planID], texts[c.database][c.new.planID]
			if size += len(before) + len(after); size > planHistoryTextBytes {
				return errors.Join(errs, errors.New("the plans are too large"))
			}
			c.old.text, c.new.text = before, after
		}
		if ctx.Err() != nil {
			return errs
		}
	}
	return errs
}

// operators returns the operators of the plans whose IDs are the keys of queries, as text. It keeps one plan at a time
// in memory, because a plan can have several megabytes.
func (r *planHistoryReader) operators(
	ctx context.Context,
	db queryStoreDatabase,
	queries map[int64]string,
) (map[int64]string, error) {
	params := make([]string, 0, len(queries))
	args := make([]any, 0, len(queries))
	for i, id := range slices.Sorted(maps.Keys(queries)) {
		params = append(params, "@p"+strconv.Itoa(i+1))
		args = append(args, id)
	}
	rows, err := r.store.deps.DB().QueryContext(ctx, fmt.Sprintf(
		"SELECT plan_id, COALESCE(query_plan, N'') FROM %ssys.query_store_plan WHERE plan_id IN (%s);",
		db.prefix,
		strings.Join(params, ","),
	), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	operators := make(map[int64]string, len(queries))
	for rows.Next() {
		var id int64
		var text string
		if err := rows.Scan(&id, &text); err != nil {
			return nil, err
		}
		plan, err := showplan.Parse(text, showplan.Options{
			Database: db.name,
			Literals: showplan.LiteralsOf(queries[id]),
		})
		if err == nil { // otherwise the change has no comparison
			operators[id] = plan.Text(planHistoryOperators)
		}
	}
	return operators, rows.Err()
}
