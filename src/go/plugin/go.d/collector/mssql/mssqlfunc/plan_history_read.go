// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"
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
}

// planChange is one or more changes of a query from one plan to another.
type planChange struct {
	database  string
	queryID   int64
	hash      string
	query     planQueryText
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
			database: db.name,
		}
		if err := rows.Scan(
			&c.queryID, &c.hash, &c.query, &c.procedure, &c.changes, &c.last, &c.extra, &c.mixed,
			&c.old.shape, &c.old.planID, &c.old.runs, &c.old.duration, &c.old.cpu, &c.old.reads, &c.old.rows,
			&c.new.shape, &c.new.planID, &c.new.runs, &c.new.duration, &c.new.cpu, &c.new.reads, &c.new.rows,
		); err != nil {
			return nil, err
		}
		changes = append(changes, c)
	}
	return changes, rows.Err()
}

// planHistorySQL finds the plan changes of one database. Query Store has no record of a change, only the runs of each
// plan per interval (1 hour by default). A run belongs to the interval in which it ended. A plan with fewer runs than
// the other can be the new one: it may run less often because it is slow.
//
// The statement divides the runs of a query into uses. A use of a plan lasts until the query runs with another plan. A
// plan came back when a run with it started after a run with another plan had ended, and that one ended after the
// previous known start of this plan. It is not enough that a run ended later: when a plan changes, some runs with the
// old plan are still under way, and can end in a later interval. They still belong to the old use.
//
// Query Store tells about the start of two runs per plan and interval. They are the points in the statement:
//   - Point 1 is the run that ended first. It took at most max_duration, which gives its earliest possible start.
//   - Point 2 is the run that ended last. Its start is exact.
//
// other_ends counts the recorded ends of other plans before such a start. When it is higher than at all earlier points
// of the plan, another plan's run ended in between, and a new use begins. If no use of another plan turns out to lie
// between two uses of a plan, they are one.
//
// Query Store does not tell everything:
//   - When the two points of an interval belong to different uses, nothing tells how many of its runs belong to which.
//     They count for neither.
//   - A run that ends after its plan came back counts for the new use, also when it started in the old one.
//
// The statistics of a change cover the whole uninterrupted use of both plans, not only the part inside the timeframe.
func planHistorySQL(db queryStoreDatabase, sortColumn string, limit int) string {
	order := "extra"
	if sortColumn == planHistoryLastChange {
		order = "last_change"
	}
	return fmt.Sprintf(`
WITH plan_shapes AS (%[5]s), timed_runs AS (
  -- Several runtime rows can describe one interval. Keep the last end paired with the latest start.
  SELECT p.query_id, p.shape, p.plan_id, rs.runtime_stats_interval_id AS interval_id,
         rs.first_execution_time, rs.last_execution_time, timing.first_started, timing.last_started,
         rs.count_executions, rs.avg_duration, rs.avg_cpu_time, rs.avg_logical_io_reads, rs.avg_rowcount,
         ROW_NUMBER() OVER (
           PARTITION BY p.query_id, p.shape, rs.runtime_stats_interval_id
           ORDER BY timing.last_started DESC, rs.last_execution_time
         ) AS latest
  FROM plan_shapes AS p
  JOIN %[1]ssys.query_store_runtime_stats rs ON rs.plan_id = p.plan_id
  -- DATEADD takes an int. Keep the microseconds even for runs longer than 24 days.
  CROSS APPLY (
    VALUES (DATEADD(MICROSECOND, -(rs.max_duration %% 1000000),
              DATEADD(SECOND, -(rs.max_duration / 1000000), rs.first_execution_time)),
            DATEADD(MICROSECOND, -(rs.last_duration %% 1000000),
              DATEADD(SECOND, -(rs.last_duration / 1000000), rs.last_execution_time)))
  ) AS timing(first_started, last_started)
  WHERE rs.count_executions > 0
), interval_usage AS (
  SELECT query_id, shape, interval_id, MAX(plan_id) AS plan_id,
         MIN(first_started) AS first_start, MIN(first_execution_time) AS first_end,
         MAX(last_started) AS last_start, MAX(CASE WHEN latest = 1 THEN last_execution_time END) AS last_end,
         SUM(count_executions) AS runs,
         SUM(avg_duration * count_executions) AS duration,
         SUM(avg_cpu_time * count_executions) AS cpu,
         SUM(avg_logical_io_reads * count_executions) AS reads,
         SUM(avg_rowcount * count_executions) AS row_count
  FROM timed_runs
  GROUP BY query_id, shape, interval_id
), neighbors AS (
  SELECT interval_usage.*, COUNT(*) OVER (PARTITION BY query_id, interval_id) AS plans
  FROM interval_usage
), settled_usage AS (
  -- Most intervals have runs with one plan only, the same as in the interval before. When these runs also started after
  -- a run of that interval had ended, no other plan's run ended in between, and the plan was in use all the time. Such
  -- intervals count as one, which saves most of the work below. The interval before them stays on its own, because it
  -- can still have runs of an older use.
  SELECT neighbors.*,
         CASE WHEN plans = 1 AND LAG(plans) OVER (PARTITION BY query_id ORDER BY interval_id, shape) = 1
                AND shape = LAG(shape) OVER (PARTITION BY query_id ORDER BY interval_id, shape)
                AND first_start > LAG(first_end) OVER (PARTITION BY query_id ORDER BY interval_id, shape)
              THEN 1 ELSE 0 END AS settled
  FROM neighbors
), stretches AS (
  SELECT settled_usage.*,
         SUM(1 - settled) OVER (PARTITION BY query_id ORDER BY interval_id, shape ROWS UNBOUNDED PRECEDING) AS stretch
  FROM settled_usage
), plan_usage AS (
  SELECT query_id, shape, MIN(interval_id) AS interval_id, MAX(plan_id) AS plan_id,
         MIN(first_start) AS first_start, MIN(first_end) AS first_end,
         -- The earliest possible start can be too early. The plan was surely in use when that run ended.
         MIN(CASE WHEN first_end < last_start THEN first_end ELSE last_start END) AS surely_used,
         MAX(last_start) AS last_start, MAX(last_end) AS last_end,
         SUM(runs) AS runs, SUM(duration) AS duration, SUM(cpu) AS cpu, SUM(reads) AS reads,
         SUM(row_count) AS row_count
  FROM stretches
  GROUP BY query_id, shape, settled, stretch
), events AS (
  -- A start comes before an end at the same time: equal times do not prove that the plan came back.
  SELECT u.*, e.point, e.ends,
         SUM(e.ends) OVER (PARTITION BY query_id ORDER BY e.at, e.ends ROWS UNBOUNDED PRECEDING)
           - SUM(e.ends) OVER (PARTITION BY query_id, shape ORDER BY e.at, e.ends ROWS UNBOUNDED PRECEDING) AS other_ends
  FROM plan_usage AS u
  CROSS APPLY (
    VALUES (1, first_start, 0), (2, last_start, 0), (1, first_end, 1), (2, last_end, 1)
  ) AS e(point, at, ends)
), starts AS (
  SELECT events.*, CASE WHEN point = 1 THEN first_end ELSE last_end END AS completed,
         CASE WHEN point = 1 THEN surely_used ELSE last_start END AS at,
         MAX(other_ends) OVER (
           PARTITION BY query_id, shape ORDER BY interval_id, point ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING
         ) AS known_ends
  FROM events
  WHERE ends = 0
), points AS (
  -- All points of a use are ordered by the time of its first point.
  SELECT starts.*,
         MAX(CASE WHEN known_ends >= other_ends THEN NULL ELSE at END) OVER (
           PARTITION BY query_id, shape ORDER BY interval_id, point ROWS UNBOUNDED PRECEDING
         ) AS used_since
  FROM starts
), boundaries AS (
  SELECT points.*,
         CASE WHEN shape = LAG(shape) OVER (PARTITION BY query_id ORDER BY %[8]s)
              THEN 0 ELSE 1 END AS changed,
         -- 1 when the two points of a plan in an interval follow each other
         CASE WHEN shape = CASE point
                WHEN 1 THEN LEAD(shape) OVER (PARTITION BY query_id ORDER BY %[8]s)
                ELSE LAG(shape) OVER (PARTITION BY query_id ORDER BY %[8]s)
              END THEN 1 ELSE 0 END AS same_plan
  FROM points
), numbered AS (
  SELECT boundaries.*, 1 - same_plan AS mixed, CASE WHEN point = 1 THEN same_plan ELSE 0 END AS counted,
         SUM(changed) OVER (
           PARTITION BY query_id ORDER BY %[8]s ROWS UNBOUNDED PRECEDING
         ) AS use_number
  FROM boundaries
), plan_uses AS (
  SELECT query_id, shape, use_number, MAX(plan_id) AS plan_id, MIN(completed) AS first_run, MAX(mixed) AS mixed,
         SUM(runs * counted) AS runs, SUM(duration * counted) AS duration, SUM(cpu * counted) AS cpu,
         SUM(reads * counted) AS reads, SUM(row_count * counted) AS row_count
  FROM numbered
  GROUP BY query_id, shape, use_number
), transitions AS (
  SELECT query_id, shape, plan_id, first_run, mixed, runs, duration, cpu, reads, row_count,
         LAG(shape) OVER (PARTITION BY query_id ORDER BY use_number) AS old_shape,
         LAG(plan_id) OVER (PARTITION BY query_id ORDER BY use_number) AS old_plan_id,
         LAG(mixed) OVER (PARTITION BY query_id ORDER BY use_number) AS old_mixed,
         LAG(runs) OVER (PARTITION BY query_id ORDER BY use_number) AS old_runs,
         LAG(duration) OVER (PARTITION BY query_id ORDER BY use_number) AS old_duration,
         LAG(cpu) OVER (PARTITION BY query_id ORDER BY use_number) AS old_cpu,
         LAG(reads) OVER (PARTITION BY query_id ORDER BY use_number) AS old_reads,
         LAG(row_count) OVER (PARTITION BY query_id ORDER BY use_number) AS old_row_count
  FROM plan_uses
), ranked AS (
  SELECT TOP %[3]d query_id, old_shape, shape, COUNT(*) AS changes, MAX(first_run) AS last_change,
         CASE WHEN SUM(runs) > 0 THEN SUM(duration) - SUM(old_duration) / NULLIF(SUM(old_runs), 0) * SUM(runs) END AS extra,
         MAX(CASE WHEN old_mixed = 1 THEN 1 ELSE mixed END) AS mixed,
         MAX(old_plan_id) AS old_plan_id, SUM(old_runs) AS old_runs, SUM(old_duration) AS old_duration,
         SUM(old_cpu) AS old_cpu, SUM(old_reads) AS old_reads, SUM(old_row_count) AS old_row_count,
         MAX(plan_id) AS plan_id, SUM(runs) AS runs, SUM(duration) AS duration,
         SUM(cpu) AS cpu, SUM(reads) AS reads, SUM(row_count) AS row_count
  FROM transitions
  WHERE old_shape IS NOT NULL AND first_run >= @after AND first_run < @before
  GROUP BY query_id, old_shape, shape
  ORDER BY %[6]s DESC
)
SELECT c.query_id, CONVERT(VARCHAR(18), q.query_hash, 1), LEFT(t.query_sql_text, %[2]d),
  COALESCE(s.name + N'.' + o.name, N''),
  c.changes, %[4]s, c.extra / 1000.0, c.mixed,
  c.old_shape, c.old_plan_id, c.old_runs, c.old_duration / NULLIF(c.old_runs, 0) / 1000.0,
  c.old_cpu / NULLIF(c.old_runs, 0) / 1000.0, c.old_reads / NULLIF(c.old_runs, 0),
  c.old_row_count / NULLIF(c.old_runs, 0),
  c.shape, c.plan_id, c.runs, c.duration / NULLIF(c.runs, 0) / 1000.0, c.cpu / NULLIF(c.runs, 0) / 1000.0,
  c.reads / NULLIF(c.runs, 0), c.row_count / NULLIF(c.runs, 0)
FROM ranked AS c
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
		"used_since, shape, interval_id, point",
	)
}
