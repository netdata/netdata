// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	queryColumnConversion = "implicitConversion"

	// queryHistoryLateMoment is the most that an execution must have run inside the timeframe to be listed when it
	// finished after it. See queryHistorySQL.
	queryHistoryLateMoment = time.Minute

	// queryHistoryConversionTime limits the search for implicit conversions. It reads the plans, which can be large.
	queryHistoryConversionTime = 5 * time.Second
)

var missingWaits = missingReason{
	text: "No wait statistics from databases that have the wait capture of Query Store turned off: " + namesMark,
}

// queryHistoryReader answers one request of Query History or Top Queries.
type queryHistoryReader struct {
	*queryStoreReader
}

// queryHistoryRow is one query of one database.
type queryHistoryRow struct {
	database queryStoreDatabase
	planID   int64 // the plan of its last execution
	queryID  int64 // the query of that plan
	values   []any // in the order of the columns
}

// queryHistoryTableRows prepares rows for the response.
func queryHistoryTableRows(found []queryHistoryRow) []queryTableRow {
	rows := make([]queryTableRow, len(found))
	for i, row := range found {
		statement := queryStoreStatement{
			database: row.database.name,
			queryID:  row.queryID,
		}
		rows[i] = queryTableRow{
			values: row.values,
			// A plan belongs to one query in one database. The last plan therefore distinguishes rows even when their
			// displayed text is truncated.
			id:        fmt.Sprintf("query:%s:%d", row.database.name, row.planID),
			statement: statement.optionID(),
			plan:      strconv.FormatInt(row.planID, 10),
		}
	}
	return rows
}

// openQueryHistory returns a reader for a Function with this name in the dashboard, and the columns of table that the
// server has.
func openQueryHistory(
	ctx context.Context,
	store *queryStore,
	function string,
	table []queryColumn,
) (*queryHistoryReader, []queryColumn, error) {
	databases, err := newQueryStoreReader(ctx, store, function, nil)
	if err != nil {
		return nil, nil, err
	}
	reader := &queryHistoryReader{
		queryStoreReader: databases,
	}
	hasWaits, err := store.hasWaits(ctx)
	if err != nil {
		return nil, nil, err
	}
	names, err := reader.columnNames(ctx)
	if err != nil {
		return nil, nil, err
	}
	return reader, slices.DeleteFunc(slices.Clone(table), func(col queryColumn) bool {
		if col.storeColumn == queryStoreWaitColumn {
			return !hasWaits
		}
		return !col.identity && !names[col.storeColumn]
	}), nil
}

// columnNames returns the lower-case names of the statistics that Query Store has on this server.
func (r *queryHistoryReader) columnNames(ctx context.Context) (map[string]bool, error) {
	for {
		db := r.databases[0]
		names, err := r.store.databaseColumns(ctx, db.prefix)
		if err == nil {
			return names, nil
		}
		if err := r.drop(ctx, db, err); err != nil {
			return nil, err
		}
	}
}

// read returns the queries with the highest values of the sort column in all databases, highest first.
func (r *queryHistoryReader) read(
	ctx context.Context,
	query queryHistoryQuery,
	cols []queryColumn,
	limit int,
) ([]queryHistoryRow, error) {
	sortIndex := queryColumnIndex(cols, query.sort)
	sortsByWaits := cols[sortIndex].storeColumn == queryStoreWaitColumn

	var rows []queryHistoryRow
	for _, db := range slices.Clone(r.databases) {
		found, capturesWaits, err := r.readDatabase(ctx, db, query, cols, limit)
		if err != nil {
			if err := r.drop(ctx, db, err); err != nil {
				return nil, err
			}
			continue
		}
		// The highest value comes first, and a missing one comes last.
		if sortsByWaits && !capturesWaits && len(found) > 0 && found[0].values[sortIndex] == nil {
			r.missing.add(missingWaits, db.name)
		}
		rows = append(rows, found...)
		slices.SortStableFunc(rows, func(a, b queryHistoryRow) int {
			return compareNumbers(b.values[sortIndex], a.values[sortIndex])
		})
		rows = rows[:min(len(rows), limit)]
	}
	return rows, nil
}

func (r *queryHistoryReader) readDatabase(
	ctx context.Context,
	db queryStoreDatabase,
	query queryHistoryQuery,
	cols []queryColumn,
	limit int,
) (_ []queryHistoryRow, capturesWaits bool, _ error) {
	// Compiling the ranking can take SQL Server longer than reading a small Query Store, so spare idle databases from it.
	active, err := r.ranQueriesSince(ctx, db, query.after)
	if err != nil || !active {
		return nil, false, err
	}

	hasWaits := slices.ContainsFunc(cols, func(c queryColumn) bool { return c.storeColumn == queryStoreWaitColumn })
	rows, err := r.store.deps.DB().QueryContext(
		ctx,
		queryHistorySQL(db, cols, hasWaits, limit),
		// Not the name: the driver declares a text with its length, and SQL Server compiles a statement for each length.
		sql.Named("sort", queryColumnIndex(cols, query.sort)),
		sql.Named("after", query.after),
		sql.Named("before", query.before),
		sql.Named("startedBefore", query.before.Add(-min(query.before.Sub(query.after)/100, queryHistoryLateMoment))),
	)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	data, err := scanQueryColumns(rows, cols, 3)
	if err != nil {
		return nil, false, err
	}
	found := make([]queryHistoryRow, len(data))
	for i, values := range data {
		found[i] = queryHistoryRow{
			database: db,
			planID:   values[len(cols)].(int64),
			queryID:  values[len(cols)+1].(int64),
			values:   values[:len(cols):len(cols)],
		}
		capturesWaits = values[len(cols)+2].(int64) != 0
	}
	return found, capturesWaits, nil
}

// ranQueriesSince reports whether Query Store has an execution that ended at after or later. Without one, queryHistorySQL
// finds nothing. An unreadable Query Store is an error, as it is for the ranking.
func (r *queryHistoryReader) ranQueriesSince(ctx context.Context, db queryStoreDatabase, after time.Time) (bool, error) {
	query := fmt.Sprintf(`
SELECT CASE WHEN EXISTS (
  SELECT 1 FROM %ssys.query_store_runtime_stats WHERE last_execution_time >= @after
) THEN 1 ELSE 0 END;`, db.prefix)
	var active bool
	err := r.store.deps.DB().QueryRowContext(ctx, query, sql.Named("after", after)).Scan(&active)
	return active, err
}

// queryHistorySQL returns a complete local ranking, including query text. A database
// can only displace rows from other databases once its whole result has been read.
// @sort is the index of the sort column in cols, so SQL Server compiles one statement for all sort columns.
func queryHistorySQL(db queryStoreDatabase, cols []queryColumn, hasWaits bool, limit int) string {
	expressions := queryHistoryExpressions(cols, db)
	var sortValues strings.Builder
	for i, col := range cols {
		if col.sortChoice {
			fmt.Fprintf(&sortValues, "\n  WHEN %d THEN CAST(ranked.[%s] AS FLOAT)", i, col.id)
		}
	}
	captureMode := "0"
	var waitColumns, waitJoins string
	if hasWaits {
		captureMode = fmt.Sprintf(
			"(SELECT MAX(wait_stats_capture_mode) FROM %ssys.database_query_store_options)",
			db.prefix,
		)
		waitColumns = `
         CASE WHEN rs.fragment = 1 THEN ws.wait_ms END AS wait_ms,
         CASE WHEN rs.fragment = 1 THEN ws.lock_wait_ms END AS lock_wait_ms,
         wsi.runtime_stats_interval_id AS wait_interval_id,`
		waitJoins = fmt.Sprintf(`
  LEFT JOIN (
    SELECT plan_id, runtime_stats_interval_id, execution_type,
           SUM(total_query_wait_time_ms) AS wait_ms,
           SUM(CASE WHEN wait_category_desc = 'Lock' THEN total_query_wait_time_ms ELSE 0 END) AS lock_wait_ms
    FROM %[1]ssys.query_store_wait_stats
    GROUP BY plan_id, runtime_stats_interval_id, execution_type
  ) AS ws ON ws.plan_id = rs.plan_id
    AND ws.runtime_stats_interval_id = rs.runtime_stats_interval_id
    AND ws.execution_type = rs.execution_type
  LEFT JOIN (
    SELECT DISTINCT runtime_stats_interval_id FROM %[1]ssys.query_store_wait_stats
  ) AS wsi ON wsi.runtime_stats_interval_id = rs.runtime_stats_interval_id`, db.prefix)
	}

	// An active interval has persisted and in-memory fragments. Qualify the entire
	// plan/interval/execution type as it would appear after a flush. Keep each fragment
	// for weighted statistics and the last execution, but count its group's waits once.
	// Query Store timestamps are execution ends. A late finisher may overlap the
	// window if the earliest end minus the longest duration precedes @startedBefore.
	// The margin avoids adding the next interval for every frequent short query.
	//
	// The statistics are sorted by the ID of the query text, because sorting long texts takes ten times as long. Equal
	// texts can have several IDs. Choose a representative only from eligible queries: under a case-insensitive
	// collation a later execution could otherwise supply a different literal for a historical result.
	return fmt.Sprintf(`WITH eligible AS (
  SELECT s.plan_id, s.runtime_stats_interval_id, s.execution_type,
         MIN(i.start_time) AS start_time, MAX(i.end_time) AS end_time
  FROM %[5]ssys.query_store_runtime_stats_interval i
  INNER JOIN %[5]ssys.query_store_runtime_stats s ON s.runtime_stats_interval_id = i.runtime_stats_interval_id
  WHERE i.end_time > @after
  GROUP BY s.plan_id, s.execution_type, s.runtime_stats_interval_id
  HAVING MAX(s.last_execution_time) >= @after
    AND (MIN(s.first_execution_time) < @before
      OR DATEDIFF_BIG(MICROSECOND, @startedBefore, MIN(s.first_execution_time)) < MAX(s.max_duration))
)
SELECT TOP %[1]d ranked.*
FROM (
SELECT
  %[2]s,
  MAX(CASE WHEN rs.execution_rank = 1 THEN rs.plan_id END) AS [lastPlan],
  MAX(CASE WHEN rs.execution_rank = 1 THEN rs.query_id END) AS [lastQuery],
  %[3]s AS [capturesWaits]
FROM (
  SELECT rs.*, q.query_id, q.query_hash, q.query_text_id,%[4]s
         ROW_NUMBER() OVER (
           PARTITION BY q.query_hash, q.query_text_id
           ORDER BY rs.last_execution_time DESC, rs.runtime_stats_id DESC
         ) AS execution_rank
  FROM (
    SELECT rs.*, eligible.start_time AS interval_start, eligible.end_time AS interval_end,
           ROW_NUMBER() OVER (
             PARTITION BY rs.plan_id, rs.runtime_stats_interval_id, rs.execution_type
             ORDER BY rs.runtime_stats_id
           ) AS fragment
    FROM eligible
    INNER JOIN %[5]ssys.query_store_runtime_stats rs ON rs.plan_id = eligible.plan_id
      AND rs.execution_type = eligible.execution_type
      AND rs.runtime_stats_interval_id = eligible.runtime_stats_interval_id
  ) AS rs
  INNER JOIN %[5]ssys.query_store_plan p ON p.plan_id = rs.plan_id
  INNER JOIN (
    SELECT q.query_id, q.query_hash,
           MIN(q.query_text_id) OVER (PARTITION BY q.query_hash, qt.query_sql_text) AS query_text_id
    FROM %[5]ssys.query_store_query q
    INNER JOIN %[5]ssys.query_store_query_text qt ON qt.query_text_id = q.query_text_id
    WHERE q.query_id IN (
      SELECT p.query_id
      FROM eligible e
      INNER JOIN %[5]ssys.query_store_plan p ON p.plan_id = e.plan_id
    )
  ) AS q ON q.query_id = p.query_id%[6]s
) AS rs
GROUP BY rs.query_hash, rs.query_text_id
) AS ranked
ORDER BY CASE @sort%[7]s
END DESC;`,
		limit, strings.Join(expressions, ",\n  "), captureMode, waitColumns, db.prefix, waitJoins, sortValues.String())
}

// queryHistoryExpressions selects the columns. Query Store has the averages of each interval, so they are weighted by
// the number of executions.
func queryHistoryExpressions(cols []queryColumn, db queryStoreDatabase) []string {
	const calls = "SUM(rs.count_executions)"
	expressions := make([]string, len(cols))
	for i, col := range cols {
		weighted := fmt.Sprintf("SUM(rs.%s * rs.count_executions)", col.storeColumn)
		var expression string
		switch {
		case col.expression != "":
			expression = col.expression
		case col.id == queryColumnText:
			expression = fmt.Sprintf(
				"(SELECT LEFT(qt.query_sql_text, %d) FROM %ssys.query_store_query_text qt WHERE qt.query_text_id = rs.query_text_id)",
				maxQueryTextLength+1,
				db.prefix,
			)
		case col.id == queryColumnDatabase:
			expression = "N'" + strings.ReplaceAll(db.name, "'", "''") + "'"
		case col.aggregate == aggregateTotal:
			expression = col.inMilliseconds(weighted)
		case col.aggregate == aggregateAverage:
			average := col.inMilliseconds(weighted + " / " + calls)
			expression = fmt.Sprintf("CASE WHEN %s > 0 THEN %s ELSE 0 END", calls, average)
		case col.aggregate == aggregateDeviation:
			expression = col.inMilliseconds(queryHistoryDeviation(col.storeColumn))
		default:
			expression = col.valueExpression("rs", col.storeColumn)
		}
		expressions[i] = fmt.Sprintf("%s AS [%s]", expression, col.id)
	}
	return expressions
}

// queryHistoryDeviation combines the deviations of the aggregated rows. Each one measures the distance to the average
// of its own row, so the distance between those averages has to be added. Rounding can leave a tiny negative variance,
// which SQRT rejects.
func queryHistoryDeviation(column string) string {
	const calls = "NULLIF(SUM(rs.count_executions), 0)"
	stdev, avg := "rs."+column, "rs.avg_"+strings.TrimPrefix(column, "stdev_")
	return fmt.Sprintf(
		"SQRT(ABS(SUM((%[1]s * %[1]s + %[2]s * %[2]s) * rs.count_executions) / %[3]s - SQUARE(SUM(%[2]s * rs.count_executions) / %[3]s)))",
		stdev, avg, calls,
	)
}

// addConversions tells for each row whether the plan of its last execution converts data types implicitly. The types
// are part of the query text, so the other plans of a query hardly differ. The server searches the text of the plans,
// which costs a tenth of reading them as XML, and sends only the warnings. The cells stay empty when the time is over.
func (r *queryHistoryReader) addConversions(ctx context.Context, rows []queryHistoryRow, cols []queryColumn) error {
	index := queryColumnIndex(cols, queryColumnConversion)
	ctx, cancel := halfOfTimeLeft(ctx, queryHistoryConversionTime)
	defer cancel()

	byDatabase := make(map[queryStoreDatabase][]queryHistoryRow)
	var databases []queryStoreDatabase
	for _, row := range rows {
		if _, ok := byDatabase[row.database]; !ok {
			databases = append(databases, row.database)
		}
		byDatabase[row.database] = append(byDatabase[row.database], row)
	}
	var errs error
	for _, db := range databases {
		for batch := range slices.Chunk(byDatabase[db], queryStoreIDBatch) {
			if err := ctx.Err(); err != nil {
				return errors.Join(errs, err)
			}
			if err := r.readConversions(ctx, db, batch, index); err != nil {
				errs = errors.Join(errs, err)
				break
			}
		}
	}
	return errs
}

// Bind plan IDs so batches of the same size reuse a compiled statement. Aggregating
// the plan text makes SQL Server unpack it only once for both checks.
func (r *queryHistoryReader) readConversions(
	ctx context.Context,
	db queryStoreDatabase,
	batch []queryHistoryRow,
	index int,
) error {
	rowOf := make(map[int64]queryHistoryRow, len(batch))
	plans := make([]int64, len(batch))
	for i, row := range batch {
		rowOf[row.planID] = row
		plans[i] = row.planID
	}
	params, args := queryStoreIDParams(plans)
	query := fmt.Sprintf(`
SELECT p.plan_id,
  CASE
    WHEN p.plan_text LIKE N'%%Implicit="1"><ScalarOperator><Identifier><ColumnReference [DT]%%' THEN 1
    WHEN p.plan_text IS NOT NULL THEN 0
  END,
  CASE WHEN p.plan_text LIKE N'%%<PlanAffectingConvert%%' THEN
    SUBSTRING(p.plan_text, w.first, NULLIF(CHARINDEX(N'</Warnings>', p.plan_text, w.first), 0) - w.first)
  END
FROM (
  SELECT plan_id, MAX(query_plan COLLATE Latin1_General_BIN2) AS plan_text
  FROM %ssys.query_store_plan
  WHERE plan_id IN (%s)
  GROUP BY plan_id
) AS p
CROSS APPLY (
  SELECT CHARINDEX(N'<PlanAffectingConvert', p.plan_text) AS first
) AS w;`, db.prefix, params)
	result, err := r.store.deps.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer result.Close()
	for result.Next() {
		var plan int64
		var ofColumn sql.NullBool // NULL when Query Store has no plan text
		var warnings sql.NullString
		if err := result.Scan(&plan, &ofColumn, &warnings); err != nil {
			return err
		}
		if ofColumn.Valid {
			rowOf[plan].values[index] = implicitConversion(ofColumn.Bool, warnings.String)
		}
	}
	return result.Err()
}

// implicitConversion names the worst effect of the implicit conversions in a plan. The warnings are the
// PlanAffectingConvert elements of the plan. SQL Server also writes them for conversions that the query asks for.
// A converted column without a warning still costs time, while a converted constant or parameter does not matter.
func implicitConversion(ofColumn bool, warnings string) string {
	estimate := false
	for warning := range strings.SplitSeq(warnings, "<PlanAffectingConvert") {
		if !convertsImplicitly(warning) {
			continue
		}
		if strings.Contains(warning, `ConvertIssue="Seek Plan"`) {
			return "Can prevent an index seek"
		}
		estimate = true
	}
	switch {
	case estimate:
		return "Can skew row estimates"
	case ofColumn:
		return "On a table column"
	default:
		return "None"
	}
}

// reImplicitConversion matches up to the converted value: CONVERT_IMPLICIT(nvarchar(20),[t].[code],0).
var reImplicitConversion = regexp.MustCompile(`CONVERT_IMPLICIT\([^(),]+(?:\([^()]*\))?,`)

// convertsImplicitly reports whether an expression of a plan has an implicit conversion of something other than a
// parameter. The names of parameters begin with @.
func convertsImplicitly(expression string) bool {
	for _, match := range reImplicitConversion.FindAllStringIndex(expression, -1) {
		if !strings.HasPrefix(expression[match[1]:], "[@") {
			return true
		}
	}
	return false
}

// compareNumbers orders the numbers of one column. A missing number is the lowest.
func compareNumbers(a, b any) int {
	switch a := a.(type) {
	case int64:
		if b, ok := b.(int64); ok {
			return cmp.Compare(a, b)
		}
	case float64:
		if b, ok := b.(float64); ok {
			return cmp.Compare(a, b)
		}
	case nil:
		if b == nil {
			return 0
		}
		return -1
	}
	return 1
}
