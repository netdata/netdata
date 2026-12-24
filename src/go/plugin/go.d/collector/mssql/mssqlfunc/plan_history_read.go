// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"
)

type planHistoryQuery struct {
	sort          string // empty selects the default
	after, before time.Time
	limit         int // the most changes to return
}

// best returns the changes that come first in the order of the request. It reorders its argument.
func (q planHistoryQuery) best(changes []planChange) []planChange {
	slices.SortStableFunc(changes, func(a, b planChange) int {
		if q.sort == planHistoryLastChange {
			return b.last.Compare(a.last)
		}
		extraA, extraB := a.extra(), b.extra()
		switch {
		case extraA.Valid && extraB.Valid:
			return cmp.Compare(extraB.V, extraA.V)
		case extraA.Valid:
			return -1
		case extraB.Valid:
			return 1
		}
		return 0
	})
	return changes[:min(len(changes), q.limit)]
}

// planHistoryReader answers one request.
type planHistoryReader struct {
	*queryStoreReader
	query planHistoryQuery
}

// read returns the plan changes in all databases, those with the highest values of the sort column first.
func (r *planHistoryReader) read(ctx context.Context) ([]planChange, error) {
	var changes []planChange
	for _, db := range slices.Clone(r.databases) {
		var merged []planChange
		var readErr error
		// All reads for a database use one connection, because the query IDs mean nothing on another server. An
		// error in one database can end the connection, so the next database does not depend on it.
		err := r.store.deps.WithFunctionConnection(ctx, func(conn Queryer, _ ServerInfo) {
			merged, readErr = r.addDatabase(ctx, conn, db, changes)
		})
		if err != nil {
			return nil, err
		}
		if readErr != nil {
			if err := r.drop(ctx, db, readErr); err != nil {
				return nil, err
			}
			continue
		}
		changes = merged
	}
	// The deadline can pass while ranking the last query in Go, with no text lookup left.
	return changes, ctx.Err()
}

// addDatabase returns the best changes of a database and those from the databases before it. It leaves the latter as
// they are, so that they are still complete when it fails.
func (r *planHistoryReader) addDatabase(
	ctx context.Context,
	conn Queryer,
	db queryStoreDatabase,
	others []planChange,
) ([]planChange, error) {
	missingText := func(c planChange) bool { return c.hash == "" }
	for attempt := 0; ; attempt++ {
		found, trimmed, err := r.findChanges(ctx, conn, db)
		if err != nil {
			return nil, err
		}
		// Keep the full sorted slice until the shortlisted changes have their texts.
		ranked := slices.Concat(others, found)
		best := r.query.best(ranked)
		if err := r.addQueryTexts(ctx, conn, db, best); err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(best, missingText) {
			return best, nil
		}

		// Query Store removed a query between statements. Only refresh if the local
		// ranking discarded possible replacements. Never chase ongoing cleanup.
		if trimmed && attempt == 0 {
			continue
		}
		if err := r.addQueryTexts(ctx, conn, db, ranked[len(best):]); err != nil {
			return nil, err
		}
		ranked = slices.DeleteFunc(ranked, missingText)
		return ranked[:min(len(ranked), r.query.limit)], nil
	}
}

// findChanges returns the best changes without texts and whether any others were discarded. It keeps one query
// at a time. Query Store has at most 200 plans per query by default, and its size limits the number of intervals.
func (r *planHistoryReader) findChanges(
	ctx context.Context,
	conn Queryer,
	db queryStoreDatabase,
) ([]planChange, bool, error) {
	rows, err := conn.QueryContext(ctx, planRunsSQL(db))
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	var trimmed bool
	var changes []planChange
	var runs []planRuns
	var queryID int64
	finishQuery := func() {
		for _, c := range findPlanChanges(runs, r.query.after, r.query.before) {
			c.database, c.queryID = db.name, queryID
			changes = append(changes, c)
		}
		if len(changes) >= 2*r.query.limit {
			trimmed = true
			changes = r.query.best(changes)
		}
		runs = runs[:0]
	}
	for rows.Next() {
		var id, longest, last int64 // durations in microseconds
		var run planRuns
		if err := rows.Scan(
			&id, &run.shape, &run.planID, &run.interval, &run.first.end, &run.last.end, &longest, &last,
			&run.runs, &run.duration, &run.cpu, &run.reads, &run.rows,
		); err != nil {
			return nil, false, err
		}
		run.first.start = run.first.end.Add(-time.Duration(longest) * time.Microsecond)
		run.last.start = run.last.end.Add(-time.Duration(last) * time.Microsecond)
		if id != queryID {
			finishQuery()
			queryID = id
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	finishQuery()
	return r.query.best(changes), trimmed || len(changes) > r.query.limit, nil
}

// planRunsSQL reads the runs of all queries of a database that have plans with different operators, query by query.
func planRunsSQL(db queryStoreDatabase) string {
	changedQueries := fmt.Sprintf(`query_id IN (
    SELECT query_id
    FROM %ssys.query_store_plan
    GROUP BY query_id
    HAVING COUNT(DISTINCT query_plan_hash) > 1
  )`, db.prefix)
	return fmt.Sprintf(`
WITH plan_shapes AS (%[2]s)
SELECT p.query_id, p.shape, p.plan_id, rs.runtime_stats_interval_id,
  rs.first_execution_time, rs.last_execution_time, rs.max_duration, rs.last_duration,
  rs.count_executions,
  rs.avg_duration * rs.count_executions / 1000.0,
  rs.avg_cpu_time * rs.count_executions / 1000.0,
  rs.avg_logical_io_reads * rs.count_executions,
  rs.avg_rowcount * rs.count_executions
FROM plan_shapes AS p
JOIN %[1]ssys.query_store_runtime_stats rs ON rs.plan_id = p.plan_id
WHERE rs.count_executions > 0
ORDER BY p.query_id;`, db.prefix, queryStoreShapesSQL(db, changedQueries))
}

// addQueryTexts completes the changes of a database.
func (r *planHistoryReader) addQueryTexts(
	ctx context.Context,
	conn Queryer,
	db queryStoreDatabase,
	changes []planChange,
) error {
	byQuery := make(map[int64][]*planChange)
	var ids []int64
	for i := range changes {
		c := &changes[i]
		if c.database != db.name {
			continue
		}
		if byQuery[c.queryID] == nil {
			ids = append(ids, c.queryID)
		}
		byQuery[c.queryID] = append(byQuery[c.queryID], c)
	}
	for batch := range slices.Chunk(ids, queryStoreIDBatch) {
		if err := r.readQueryTexts(ctx, conn, db, batch, byQuery); err != nil {
			return err
		}
	}
	return nil
}

func (r *planHistoryReader) readQueryTexts(
	ctx context.Context,
	conn Queryer,
	db queryStoreDatabase,
	batch []int64,
	changes map[int64][]*planChange,
) error {
	params, args := queryStoreIDParams(batch)
	rows, err := conn.QueryContext(ctx, fmt.Sprintf(`
SELECT q.query_id, CONVERT(VARCHAR(18), q.query_hash, 1), LEFT(t.query_sql_text, %[2]d),
  COALESCE(s.name + N'.' + o.name, N'')
FROM %[1]ssys.query_store_query q
JOIN %[1]ssys.query_store_query_text t ON t.query_text_id = q.query_text_id%[3]s
WHERE q.query_id IN (%[4]s);`,
		db.prefix,
		maxQueryTextLength+1,
		fmt.Sprintf(queryStoreProcedures, db.prefix),
		params,
	), args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var id int64
		var hash, procedure string
		var text planQueryText
		if err := rows.Scan(&id, &hash, &text, &procedure); err != nil {
			return err
		}
		for _, c := range changes[id] {
			c.hash, c.query, c.procedure = hash, text, procedure
		}
	}
	return rows.Err()
}
