// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

// queryPlanStatements is how many queries the selector offers. Rows of other Functions open any query.
const queryPlanStatements = 200

// queryPlanReader answers one request.
type queryPlanReader struct {
	*queryStoreReader
}

// listedStatement is a query that the selector offers.
type listedStatement struct {
	queryStoreStatement
	text     string
	runs     int64
	duration float64 // of all runs together, in milliseconds
}

// plannedStatement is the query to show.
type plannedStatement struct {
	queryStoreStatement
	text      planQueryText
	hash      string
	variant   bool // one of several plans that SQL Server chooses by the value of a parameter
	procedure string
	queryIDs  []int64
	plans     []queryPlanShape // the one with the most total time first
}

// errStatementGone means that Query Store does not have the query. It may never have had it.
var errStatementGone = errors.New("Query Store does not have this query, or not anymore")

// listStatements returns the queries with the most total time in all databases. With an error it returns those it has
// read so far.
func (r *queryPlanReader) listStatements(ctx context.Context) ([]listedStatement, error) {
	var listed []listedStatement
	for _, db := range slices.Clone(r.databases) {
		found, err := r.listDatabase(ctx, db)
		if err != nil {
			if err := r.drop(ctx, db, err); err != nil {
				return listed, err
			}
			continue
		}
		listed = append(listed, found...)
		slices.SortStableFunc(listed, func(a, b listedStatement) int { return cmp.Compare(b.duration, a.duration) })
		listed = listed[:min(len(listed), queryPlanStatements)]
	}
	return listed, nil
}

func (r *queryPlanReader) listDatabase(ctx context.Context, db queryStoreDatabase) ([]listedStatement, error) {
	// Text IDs differ for the same text in some cases. The first one stands for them, so that the ranking carries
	// numbers instead of texts.
	query := fmt.Sprintf(`
SELECT q.query_id, LEFT(t.query_sql_text, %[2]d), q.runs, q.duration / 1000.0
FROM (
  SELECT TOP %[3]d MIN(q.query_id) AS query_id, q.text_id, SUM(p.runs) AS runs, SUM(p.duration) AS duration
  FROM (
    SELECT q.query_id, q.query_hash, MIN(t.query_text_id) OVER (PARTITION BY q.query_hash, t.query_sql_text) AS text_id
    FROM %[1]ssys.query_store_query q
    JOIN %[1]ssys.query_store_query_text t ON t.query_text_id = q.query_text_id
  ) AS q
  JOIN (
    SELECT p.query_id, SUM(rs.count_executions) AS runs, SUM(rs.avg_duration * rs.count_executions) AS duration
    FROM %[1]ssys.query_store_runtime_stats rs
    JOIN %[1]ssys.query_store_plan p ON p.plan_id = rs.plan_id
    GROUP BY p.query_id
  ) AS p ON p.query_id = q.query_id
  GROUP BY q.query_hash, q.text_id
  ORDER BY duration DESC
) AS q
JOIN %[1]ssys.query_store_query_text t ON t.query_text_id = q.text_id
ORDER BY q.duration DESC;`, db.prefix, maxQueryTextLength+1, queryPlanStatements)
	rows, err := r.store.deps.DB().QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var listed []listedStatement
	for rows.Next() {
		statement := listedStatement{
			queryStoreStatement: queryStoreStatement{
				database: db.name,
			},
		}
		if err := rows.Scan(&statement.queryID, &statement.text, &statement.runs, &statement.duration); err != nil {
			return nil, err
		}
		listed = append(listed, statement)
	}
	return listed, rows.Err()
}

// database returns the database of a requested query.
func (r *queryPlanReader) database(name string) (queryStoreDatabase, error) {
	if i := slices.IndexFunc(r.databases, func(d queryStoreDatabase) bool { return d.name == name }); i >= 0 {
		return r.databases[i], nil
	}
	for _, d := range r.missing {
		if slices.Contains(d.names, name) {
			return queryStoreDatabase{}, missingDatabase(d.reason, name)
		}
	}
	if slices.Contains(r.off, name) {
		return queryStoreDatabase{}, missingDatabase(missingTurnedOff, name)
	}
	return queryStoreDatabase{}, errStatementGone
}

func missingDatabase(reason missingReason, database string) *unreadableError {
	var missing missingData
	missing.add(reason, database)
	return &unreadableError{
		missing: missing,
	}
}

// databaseError names the database when err is about it.
func (r *queryPlanReader) databaseError(ctx context.Context, db queryStoreDatabase, err error) error {
	if reason, ok := r.reasonOf(ctx, err); ok {
		return missingDatabase(reason, db.name)
	}
	return err
}

// statement returns a query with all its plans, or errStatementGone.
func (r *queryPlanReader) statement(ctx context.Context, id queryStoreStatement) (*plannedStatement, error) {
	db, err := r.database(id.database)
	if err != nil {
		return nil, err
	}
	statement := &plannedStatement{
		queryStoreStatement: id,
	}
	err = r.store.deps.DB().QueryRowContext(ctx, fmt.Sprintf(`
SELECT LEFT(t.query_sql_text, %[2]d), CONVERT(VARCHAR(18), q.query_hash, 1),
  CASE WHEN RIGHT(t.query_sql_text, 400) LIKE N'%%PLAN PER VALUE(%%' THEN 1 ELSE 0 END,
  COALESCE(s.name + N'.' + o.name, N'')
FROM %[1]ssys.query_store_query q
JOIN %[1]ssys.query_store_query_text t ON t.query_text_id = q.query_text_id%[3]s
WHERE q.query_id = @query;`, db.prefix, maxQueryTextLength+1, fmt.Sprintf(queryStoreProcedures, db.prefix)),
		sql.Named("query", id.queryID),
	).Scan(&statement.text, &statement.hash, &statement.variant, &statement.procedure)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errStatementGone
	}
	if err != nil {
		return nil, r.databaseError(ctx, db, err)
	}

	if err := r.readPlans(ctx, db, statement); err != nil {
		return nil, r.databaseError(ctx, db, err)
	}
	if len(statement.plans) == 0 {
		return nil, errStatementGone
	}
	return statement, nil
}

func (r *queryPlanReader) readPlans(ctx context.Context, db queryStoreDatabase, statement *plannedStatement) error {
	query := fmt.Sprintf(`
SELECT p.query_id, p.plan_id, p.shape, p.is_forced_plan, p.force_failure_count,
  CASE WHEN p.force_failure_count > 0 THEN COALESCE(p.last_force_failure_reason_desc, N'') ELSE N'' END,
  p.initial_compile_start_time,
  COALESCE(rs.runs, 0), COALESCE(rs.duration, 0) / 1000.0, COALESCE(rs.cpu, 0) / 1000.0,
  COALESCE(rs.reads, 0), COALESCE(rs.row_count, 0), rs.first_run, rs.last_run
FROM (%[2]s) AS p
OUTER APPLY (
  SELECT SUM(rs.count_executions) AS runs,
         SUM(rs.avg_duration * rs.count_executions) AS duration,
         SUM(rs.avg_cpu_time * rs.count_executions) AS cpu,
         SUM(rs.avg_logical_io_reads * rs.count_executions) AS reads,
         SUM(rs.avg_rowcount * rs.count_executions) AS row_count,
         MIN(rs.first_execution_time) AS first_run,
         MAX(rs.last_execution_time) AS last_run
  FROM %[1]ssys.query_store_runtime_stats rs
  WHERE rs.plan_id = p.plan_id
) AS rs;`, db.prefix, queryStoreShapesSQL(db, fmt.Sprintf(`query_id IN (
    SELECT q.query_id
    FROM %[1]ssys.query_store_query one
    JOIN %[1]ssys.query_store_query_text one_text ON one_text.query_text_id = one.query_text_id
    JOIN %[1]ssys.query_store_query q ON q.query_hash = one.query_hash
    JOIN %[1]ssys.query_store_query_text t ON t.query_text_id = q.query_text_id
    WHERE one.query_id = @query AND t.query_sql_text = one_text.query_sql_text
  )`, db.prefix)))
	rows, err := r.store.deps.DB().QueryContext(ctx, query, sql.Named("query", statement.queryID))
	if err != nil {
		return err
	}
	defer rows.Close()

	byHash := make(map[string]int)
	for rows.Next() {
		var plan storedPlan
		var hash string
		var usage planRuntime
		var first, last sql.NullTime
		if err := rows.Scan(
			&plan.queryID, &plan.id, &hash, &plan.forced, &plan.forceFailures, &plan.forceReason, &plan.compiled,
			&usage.runs, &usage.duration, &usage.cpu, &usage.reads, &usage.rows, &first, &last,
		); err != nil {
			return err
		}
		usage.first, usage.last = first.Time, last.Time
		i, ok := byHash[hash]
		if !ok {
			i = len(statement.plans)
			byHash[hash] = i
			statement.plans = append(statement.plans, queryPlanShape{
				hash: hash,
			})
		}
		statement.plans[i].add(plan, usage)
		statement.queryIDs = append(statement.queryIDs, plan.queryID)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	slices.Sort(statement.queryIDs)
	statement.queryIDs = slices.Compact(statement.queryIDs)
	for _, shape := range statement.plans {
		slices.SortFunc(shape.plans, func(a, b storedPlan) int { return cmp.Compare(a.id, b.id) })
	}
	slices.SortFunc(statement.plans, func(a, b queryPlanShape) int {
		return cmp.Or(cmp.Compare(b.duration, a.duration), cmp.Compare(b.latestPlan().id, a.latestPlan().id))
	})
	return nil
}

// planText returns the Showplan XML of a plan. It is empty when Query Store has the plan without its text.
func (r *queryPlanReader) planText(ctx context.Context, database string, planID int64) (string, error) {
	db, err := r.database(database)
	if err != nil {
		return "", err
	}
	var text sql.NullString
	err = r.store.deps.DB().QueryRowContext(
		ctx,
		fmt.Sprintf("SELECT query_plan FROM %ssys.query_store_plan WHERE plan_id = @plan;", db.prefix),
		sql.Named("plan", planID),
	).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errStatementGone
	}
	if err != nil {
		return "", r.databaseError(ctx, db, err)
	}
	return text.String, nil
}

// halfOfTimeLeft bounds additional work, so that it cannot cost the request what it already has.
func halfOfTimeLeft(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(deadline)/2)
	}
	return context.WithTimeout(ctx, limit)
}
