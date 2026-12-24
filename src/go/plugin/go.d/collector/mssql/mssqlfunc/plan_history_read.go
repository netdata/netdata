// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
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
// plan has two points in an interval. Order a possible return by its start, before any first completion at the same
// instant. Report and filter both points by their observed completion. It is not enough that the last run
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
      SELECT query_id, shape, use_number, MAX(plan_id) AS plan_id, MIN(completed) AS first_run, MAX(mixed) AS mixed,
             SUM(runs * counted) AS runs, SUM(duration * counted) AS duration, SUM(cpu * counted) AS cpu,
             SUM(reads * counted) AS reads, SUM(row_count * counted) AS row_count
      FROM (
        SELECT points.*, 1 - same_plan AS mixed, CASE WHEN point = 1 THEN same_plan ELSE 0 END AS counted,
               SUM(starts) OVER (
                 PARTITION BY query_id ORDER BY %[8]s ROWS UNBOUNDED PRECEDING
               ) AS use_number
        FROM (
          SELECT points.*,
                 CASE WHEN shape = LAG(shape) OVER (PARTITION BY query_id ORDER BY %[8]s)
                      THEN 0 ELSE 1 END AS starts,
                 -- 1 when the two points of a plan in an interval follow each other
                 CASE WHEN shape = CASE point
                        WHEN 1 THEN LEAD(shape) OVER (PARTITION BY query_id ORDER BY %[8]s)
                        ELSE LAG(shape) OVER (PARTITION BY query_id ORDER BY %[8]s)
                      END THEN 1 ELSE 0 END AS same_plan
          FROM (
            SELECT used.*, points.point, points.at, points.completed, points.priority
            FROM (
              SELECT query_id, shape, interval_id, MAX(plan_id) AS plan_id,
                     MIN(first_execution_time) AS first_run, MAX(started) AS last_start,
                     MAX(CASE WHEN latest = 1 THEN last_execution_time END) AS last_end,
                     SUM(count_executions) AS runs,
                     SUM(avg_duration * count_executions) AS duration,
                     SUM(avg_cpu_time * count_executions) AS cpu,
                     SUM(avg_logical_io_reads * count_executions) AS reads,
                     SUM(avg_rowcount * count_executions) AS row_count
              FROM (
                -- Several runtime rows can describe one interval. Keep the end paired with the latest start.
                SELECT p.query_id, p.shape, p.plan_id, rs.runtime_stats_interval_id AS interval_id,
                       rs.first_execution_time, rs.last_execution_time, timing.started,
                       rs.count_executions, rs.avg_duration, rs.avg_cpu_time, rs.avg_logical_io_reads, rs.avg_rowcount,
                       ROW_NUMBER() OVER (
                         PARTITION BY p.query_id, p.shape, rs.runtime_stats_interval_id
                         ORDER BY timing.started DESC, rs.last_execution_time
                       ) AS latest
                FROM (%[5]s) AS p
                JOIN %[1]ssys.query_store_runtime_stats rs ON rs.plan_id = p.plan_id
                -- DATEADD takes an int. Keep the microseconds even for runs longer than 24 days.
                CROSS APPLY (VALUES (DATEADD(MICROSECOND, -(rs.last_duration %% 1000000),
                                     DATEADD(SECOND, -(rs.last_duration / 1000000), rs.last_execution_time)))) AS timing(started)
                WHERE rs.count_executions > 0
              ) AS stats
              GROUP BY query_id, shape, interval_id
            ) AS used
            CROSS APPLY (
              VALUES (1, first_run, first_run, 1),
                     (2, CASE WHEN last_start > first_run THEN last_start ELSE first_run END, last_end,
                         CASE WHEN last_start > first_run THEN 0 ELSE 1 END)
            ) AS points(point, at, completed, priority)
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
		"interval_id, at, priority, first_run DESC, plan_id, point",
	)
}

var errPlanTextsTooLarge = errors.New("the plans are too large")

// addTexts spends both budgets in rank order. Only consecutive changes from the same database can share a read.
func (r *planHistoryReader) addTexts(ctx context.Context, changes []planChange) error {
	ctx, cancel := halfOfTimeLeft(ctx, planHistoryTextTime)
	defer cancel()

	var errs error
	remaining := planHistoryTextBytes
	failed := make(map[queryStoreDatabase]bool)
	for len(changes) > 0 && ctx.Err() == nil {
		db := changes[0].database
		n := 1
		for n < len(changes) && n < planHistoryTextBatch && changes[n].database == db {
			n++
		}
		batch := changes[:n]
		changes = changes[n:]
		if failed[db] {
			continue
		}

		texts, err := r.operators(ctx, db, batch, remaining)
		for i := range batch {
			c := &batch[i]
			before, haveOld := texts[c.old.planID]
			after, haveNew := texts[c.new.planID]
			if err != nil && (!haveOld || !haveNew) {
				continue // A later pair may reuse two plans that were already read.
			}
			remaining -= len(before) + len(after)
			if remaining < 0 {
				return errors.Join(errs, errPlanTextsTooLarge)
			}
			c.old.text, c.new.text = before, after
		}
		if err != nil {
			if errors.Is(err, errPlanTextsTooLarge) {
				return errors.Join(errs, err)
			}
			failed[db] = true
			errs = errors.Join(errs, fmt.Errorf("database %s: %w", db.name, err))
		}
	}
	return errs
}

// operators reads each plan once, in order of first use. A timeout can leave earlier comparisons complete.
// Keep just one XML document at a time and at most the remaining response budget of rendered text.
func (r *planHistoryReader) operators(
	ctx context.Context,
	db queryStoreDatabase,
	batch []planChange,
	remaining int,
) (map[int64]string, error) {
	queries := make(map[int64]string)
	var params []string
	var args []any
	var order strings.Builder
	for _, c := range batch {
		for _, id := range [...]int64{c.old.planID, c.new.planID} {
			if _, seen := queries[id]; seen {
				continue
			}
			queries[id] = c.query
			args = append(args, id)
			param := "@p" + strconv.Itoa(len(args))
			params = append(params, param)
			fmt.Fprintf(&order, " WHEN %s THEN %d", param, len(args))
		}
	}
	rows, err := r.store.deps.DB().QueryContext(ctx, fmt.Sprintf(
		"SELECT plan_id, COALESCE(query_plan, N'') FROM %ssys.query_store_plan WHERE plan_id IN (%s) ORDER BY CASE plan_id%s END;",
		db.prefix, strings.Join(params, ","), order.String(),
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
			return operators, err
		}
		plan, err := showplan.Parse(text, showplan.Options{
			Database: db.name,
			Literals: showplan.LiteralsOf(queries[id]),
		})
		if err != nil {
			operators[id] = ""
			continue
		}
		rendered := plan.Text(planHistoryOperators)
		remaining -= len(rendered)
		if remaining < 0 {
			return operators, errPlanTextsTooLarge
		}
		operators[id] = rendered
	}
	return operators, rows.Err()
}
