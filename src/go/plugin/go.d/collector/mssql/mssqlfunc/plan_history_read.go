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
	sort          string               // empty selects the default
	statement     *queryStoreStatement // nil selects all queries
	after, before time.Time
	limit         int // the most changes to return
}

// best discards changes below the cutoff. Ties keep their input order.
func (q planHistoryQuery) best(changes []planChange, limit int) []planChange {
	if len(changes) <= limit {
		return changes
	}
	q.rank(changes)
	return changes[:limit]
}

func (q planHistoryQuery) rank(changes []planChange) {
	extra := planChange.extraCPU
	switch q.sort {
	case planHistoryLastChange:
		slices.SortStableFunc(changes, func(a, b planChange) int { return b.last.Compare(a.last) })
		return
	case planHistoryExtraTime:
		extra = planChange.extraTime
	case planHistoryExtraReads:
		extra = planChange.extraReads
	}
	slices.SortStableFunc(changes, func(a, b planChange) int {
		extraA, extraB := extra(a), extra(b)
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
}

// planHistoryReader answers one request.
type planHistoryReader struct {
	*queryStoreReader
	query        planHistoryQuery
	selectedText planQueryText // label for a statement with no changes
}

// read returns the plan changes in all databases, those with the highest values of the sort column first.
func (r *planHistoryReader) read(ctx context.Context) ([]planChange, error) {
	if id := r.query.statement; id != nil {
		db, err := r.database(id.database)
		if err != nil {
			return nil, err
		}
		// The other databases do not matter, nor do the reasons why some cannot be read.
		r.databases, r.missing, r.off = []queryStoreDatabase{db}, nil, nil
	}
	var changes []planChange
	for _, db := range slices.Clone(r.databases) {
		var merged []planChange
		var readErr error
		// All reads for a database use one connection, because the query IDs mean nothing on another server. An
		// error in one database can end the connection, so the next database does not depend on it.
		err := r.store.deps.WithFunctionConnection(ctx, func(conn Queryer, _ ServerInfo) {
			merged, readErr = r.addDatabase(ctx, conn, db, changes)
			if readErr == nil && r.query.statement != nil && len(merged) == 0 {
				r.selectedText, readErr = r.statementText(ctx, conn, db)
			}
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

// statementText returns the text of the selected query, or errStatementGone.
func (r *planHistoryReader) statementText(ctx context.Context, conn Queryer, db queryStoreDatabase) (planQueryText, error) {
	id := r.query.statement.queryID
	var found planChange
	err := r.readQueryTexts(ctx, conn, db, []int64{id}, map[int64][]*planChange{
		id: {&found},
	})
	if err == nil && found.hash == "" {
		err = errStatementGone
	}
	return found.query, err
}

// addDatabase returns the best changes of a database and those from the databases before it. It leaves the latter as
// they are, so that they are still complete when it fails.
func (r *planHistoryReader) addDatabase(
	ctx context.Context,
	conn Queryer,
	db queryStoreDatabase,
	others []planChange,
) ([]planChange, error) {
	found, err := r.findChanges(ctx, conn, db)
	if err != nil {
		return nil, err
	}
	ranked := slices.Concat(others, found)
	r.query.rank(ranked)
	candidates, err := r.addQueryTexts(ctx, conn, db, ranked)
	if err != nil {
		return nil, err
	}
	if len(candidates) < len(ranked) {
		// Choose replacements once. If cleanup continues, keep every complete
		// candidate, including earlier databases' rows below the cutoff.
		candidates, err = r.addQueryTexts(ctx, conn, db, candidates)
		if err != nil {
			return nil, err
		}
		candidates = slices.DeleteFunc(candidates, func(c planChange) bool { return c.hash == "" })
	}
	return candidates[:min(len(candidates), r.query.limit)], nil
}

// findChanges keeps one query's runs at a time. No query can contribute more
// than limit rows to the result. Keeping twice that many local candidates
// leaves enough replacements if any one query disappears during text lookup.
func (r *planHistoryReader) findChanges(
	ctx context.Context,
	conn Queryer,
	db queryStoreDatabase,
) ([]planChange, error) {
	var args []any
	if id := r.query.statement; id != nil {
		args = append(args, sql.Named("query", id.queryID))
	}
	rows, err := conn.QueryContext(ctx, planRunsSQL(db, r.query.statement != nil), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	limit := r.query.limit
	var changes []planChange
	var runs []planRuns
	var queryID int64
	finishQuery := func() {
		pairs := findPlanChanges(runs, r.query.after, r.query.before)
		for _, c := range r.query.best(pairs, limit) {
			c.database, c.queryID = db.name, queryID
			changes = append(changes, c)
		}
		// Trim when the reserve has doubled. Compare by division before
		// multiplying a limit that may come from an unchecked config file.
		if len(changes)/4 >= limit {
			changes = r.query.best(changes, 2*limit)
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
			return nil, err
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
		return nil, err
	}
	finishQuery()
	if len(changes)/2 >= limit {
		changes = r.query.best(changes, 2*limit)
	}
	return changes, nil
}

// planRunsSQL reads the runs of the queries of a database that have plans with different operators, query by query. They
// are all queries, or those of the selected statement.
func planRunsSQL(db queryStoreDatabase, selected bool) string {
	changedQueries := fmt.Sprintf(`query_id IN (
    SELECT query_id
    FROM %ssys.query_store_plan
    GROUP BY query_id
    HAVING COUNT(DISTINCT query_plan_hash) > 1
  )`, db.prefix)
	if selected {
		changedQueries += " AND " + queryStoreStatementSQL(db)
	}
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

// addQueryTexts fills the shortlisted changes and all their other pairs in the reserve.
// It removes all pairs of missing queries and keeps the remaining candidates in order.
func (r *planHistoryReader) addQueryTexts(
	ctx context.Context,
	conn Queryer,
	db queryStoreDatabase,
	changes []planChange,
) ([]planChange, error) {
	byQuery := make(map[int64][]*planChange)
	var ids []int64
	needText := false
	for i := range changes {
		c := &changes[i]
		if c.database != db.name {
			continue
		}
		if byQuery[c.queryID] == nil {
			if i >= r.query.limit {
				continue
			}
			ids = append(ids, c.queryID)
			needText = needText || c.hash == ""
		}
		byQuery[c.queryID] = append(byQuery[c.queryID], c)
	}
	// If cleanup exposed a replacement, group it with the surviving choices.
	if !needText {
		return changes, nil
	}
	for batch := range slices.Chunk(ids, queryStoreIDBatch) {
		if err := r.readQueryTexts(ctx, conn, db, batch, byQuery); err != nil {
			return nil, err
		}
	}
	return slices.DeleteFunc(changes, func(c planChange) bool {
		return c.database == db.name && byQuery[c.queryID] != nil
	}), nil
}

func (r *planHistoryReader) readQueryTexts(
	ctx context.Context,
	conn Queryer,
	db queryStoreDatabase,
	batch []int64,
	changes map[int64][]*planChange,
) error {
	params, args := queryStoreIDParams(batch)
	// Compare only the shortlisted texts. When they span multiple batches,
	// include hash peers to give equal statements the same ID in every batch.
	scope := "q.query_id IN (" + params + ")"
	if len(changes) > len(batch) && r.query.statement == nil {
		scope = "q.query_hash IN (SELECT query_hash FROM " + db.prefix + "sys.query_store_query WHERE query_id IN (" + params + "))"
	}
	rows, err := conn.QueryContext(ctx, fmt.Sprintf(`
SELECT q.query_id, CONVERT(VARCHAR(18), q.query_hash, 1), LEFT(q.query_sql_text, %[2]d),
  COALESCE(s.name + N'.' + o.name, N''), q.statement_id
FROM (
  SELECT q.query_id, q.query_hash, q.object_id, t.query_sql_text,
         MIN(q.query_id) OVER (PARTITION BY q.query_hash, t.query_sql_text) AS statement_id
  FROM %[1]ssys.query_store_query q
  JOIN %[1]ssys.query_store_query_text t ON t.query_text_id = q.query_text_id
  WHERE %[5]s
) AS q%[3]s
WHERE q.query_id IN (%[4]s);`,
		db.prefix,
		maxQueryTextLength+1,
		fmt.Sprintf(queryStoreProcedures, db.prefix),
		params, scope,
	), args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var id, statementID int64
		var hash, procedure string
		var text planQueryText
		if err := rows.Scan(&id, &hash, &text, &procedure, &statementID); err != nil {
			return err
		}
		for _, c := range changes[id] {
			c.hash, c.query, c.procedure = hash, text, procedure
			c.statementID = statementID
		}
		// Only the latest lookup proves the query still exists. Keep the key
		// so the comparison scope stays the same for subsequent batches.
		changes[id] = nil
	}
	return rows.Err()
}
