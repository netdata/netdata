// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	mssqlDriver "github.com/microsoft/go-mssqldb"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlquery"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const (
	queryHistoryConversionColumn = "implicitConversion"

	// queryStoreWaitColumn is the column of sys.query_store_wait_stats that the wait columns need.
	queryStoreWaitColumn = "total_query_wait_time_ms"

	// laterText leaves a cell empty that the reader fills only for the rows it returns.
	laterText = "CAST(NULL AS NVARCHAR(1))"

	// queryHistoryLateMoment is the most that an execution must have run inside the timeframe to be listed when it
	// finished after it. See queryHistorySource.
	queryHistoryLateMoment = time.Minute

	// queryHistoryConversionTime limits the search for implicit conversions. It reads the plans, which can be large.
	queryHistoryConversionTime = 5 * time.Second

	// queryHistoryPlanBatch is how many plans one statement reads, so a search that runs out of time keeps the rest.
	queryHistoryPlanBatch = 100
)

// Reasons why the data of a database is missing. The names of the databases follow.
const (
	missingNotOnline  = "No data from databases that are not online"
	missingSingleUser = "No data from databases in single-user mode that the monitoring login cannot open"
	missingPermission = "No data from databases that the monitoring login may not read. It needs a user in each of them"
	missingReplica    = "No data from databases on an availability replica that does not allow reads"
	missingWaits      = "No wait statistics from databases that have the wait capture of Query Store turned off"
)

// queryHistoryDatabases lists the user databases with Query Store on, also those that cannot be read.
// READPAST leaves out a database that is being created. Without it the read waits until CREATE DATABASE ends.
const queryHistoryDatabases = `
SELECT name,
  CASE WHEN state_desc = 'ONLINE' THEN 1 ELSE 0 END AS online,
  CASE WHEN user_access_desc = 'SINGLE_USER' AND HAS_DBACCESS(name) = 0 THEN 1 ELSE 0 END AS in_use
FROM sys.databases WITH (READPAST)
WHERE is_query_store_on = 1
  AND name NOT IN ('master', 'tempdb', 'model', 'msdb')
ORDER BY name;
`

type queryStoreDatabase struct {
	name   string
	prefix string // precedes the schema of its objects
}

// queryHistoryRow is one query of one database.
type queryHistoryRow struct {
	database queryStoreDatabase
	planID   int64 // the plan of its last execution
	values   []any // in the order of the columns
}

// missingData groups databases by the reason why data is missing, in the order of the first occurrence.
type missingData []missingDatabases

type missingDatabases struct {
	reason string
	names  []string
}

func (m *missingData) add(reason, database string) {
	i := slices.IndexFunc(*m, func(d missingDatabases) bool { return d.reason == reason })
	if i < 0 {
		i = len(*m)
		*m = append(*m, missingDatabases{
			reason: reason,
		})
	}
	(*m)[i].names = append((*m)[i].names, database)
}

// texts returns one sentence per reason, without the period.
func (m missingData) texts() []string {
	texts := make([]string, len(m))
	for i, d := range m {
		texts[i] = d.reason + ": " + strings.Join(d.names, ", ")
	}
	return texts
}

// unreadableError tells why none of the databases with Query Store on can be read.
type unreadableError struct {
	missing missingData
}

func (e *unreadableError) Error() string {
	return strings.Join(e.missing.texts(), ". ")
}

// deniesAccess reports whether a grant or a database user would make some database readable.
func (e *unreadableError) deniesAccess() bool {
	return slices.ContainsFunc(e.missing, func(d missingDatabases) bool { return d.reason == missingPermission })
}

// queryHistoryReader answers one request. It reads the databases one after the other, so that one which cannot be
// read does not hide the others.
type queryHistoryReader struct {
	store     *queryStore
	databases []queryStoreDatabase // that can be read, as far as known
	missing   missingData
}

func newQueryHistoryReader(ctx context.Context, store *queryStore) (*queryHistoryReader, error) {
	r := &queryHistoryReader{
		store: store,
	}
	if store.deps.ServerInfo().AzureSQLDatabase {
		name, err := store.sampleDatabase(ctx)
		if err != nil {
			return nil, err
		}
		r.databases = []queryStoreDatabase{
			{
				name: name,
			},
		}
		return r, nil
	}

	rows, err := store.deps.DB().QueryContext(ctx, queryHistoryDatabases)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var online, inUse bool
		if err := rows.Scan(&name, &online, &inUse); err != nil {
			return nil, err
		}
		switch {
		case !online:
			r.missing.add(missingNotOnline, name)
		case inUse:
			r.missing.add(missingSingleUser, name)
		default:
			r.databases = append(r.databases, queryStoreDatabase{
				name:   name,
				prefix: databasePrefix(name),
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	switch {
	case len(r.databases) > 0:
		return r, nil
	case len(r.missing) > 0:
		return nil, &unreadableError{
			missing: r.missing,
		}
	default:
		return nil, errQueryStoreNotEnabled
	}
}

// drop continues without a database whose read failed with err. It returns an error when the request cannot continue:
// err itself when it is not about the database, or an unreadableError when no database is left.
func (r *queryHistoryReader) drop(ctx context.Context, db queryStoreDatabase, err error) error {
	reason := missingReason(ctx, err)
	if reason == "" {
		return err
	}
	r.missing.add(reason, db.name)
	r.databases = slices.DeleteFunc(r.databases, func(d queryStoreDatabase) bool { return d == db })
	if len(r.databases) == 0 {
		return &unreadableError{
			missing: r.missing,
		}
	}
	return nil
}

// columns returns the lower-case names of the statistics that Query Store has on this server.
func (r *queryHistoryReader) columns(ctx context.Context) (map[string]bool, error) {
	hasWaits, err := r.store.hasWaits(ctx)
	if err != nil {
		return nil, err
	}

	for {
		db := r.databases[0]
		columns, err := r.store.databaseColumns(ctx, db.prefix)
		if err == nil {
			columns = maps.Clone(columns)
			columns[queryStoreWaitColumn] = hasWaits
			return columns, nil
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
	sortIndex := slices.IndexFunc(cols, func(c queryColumn) bool { return c.Name == query.sort })
	sortsByWaits := cols[sortIndex].DBColumn == queryStoreWaitColumn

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
	return r.addTexts(ctx, rows, cols)
}

func (r *queryHistoryReader) readDatabase(
	ctx context.Context,
	db queryStoreDatabase,
	query queryHistoryQuery,
	cols []queryColumn,
	limit int,
) (_ []queryHistoryRow, capturesWaits bool, _ error) {
	hasWaits := slices.ContainsFunc(cols, func(c queryColumn) bool { return c.DBColumn == queryStoreWaitColumn })
	rows, err := r.store.deps.DB().QueryContext(
		ctx,
		queryHistorySQL(db, cols, hasWaits, query.sort, limit),
		sql.Named("after", query.after),
		sql.Named("before", query.before),
		sql.Named("startedBefore", query.before.Add(-min(query.before.Sub(query.after)/100, queryHistoryLateMoment))),
	)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	specs := make([]sqlquery.ScanColumnSpec, len(cols), len(cols)+2)
	for i, col := range cols {
		specs[i] = queryColumnScanSpec(col)
		specs[i].KeepNull = true
	}
	number := sqlquery.ScanColumnSpec{
		Type: sqlquery.ScanValueInteger,
	}
	data, err := sqlquery.ScanTypedRows(rows, append(specs, number, number))
	if err != nil {
		return nil, false, err
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}

	found := make([]queryHistoryRow, len(data))
	for i, values := range data {
		found[i] = queryHistoryRow{
			database: db,
			planID:   values[len(cols)].(int64),
			values:   values[:len(cols):len(cols)],
		}
		capturesWaits = values[len(cols)+1].(int64) != 0
	}
	return found, capturesWaits, nil
}

// queryHistorySQL returns the statement that lists the limit highest queries of one database by sortColumn. Two
// columns follow cols: the plan of the last execution, and whether Query Store captures waits now.
func queryHistorySQL(db queryStoreDatabase, cols []queryColumn, hasWaits bool, sortColumn string, limit int) string {
	captureMode := "0"
	if hasWaits {
		captureMode = fmt.Sprintf(
			"(SELECT MAX(wait_stats_capture_mode) FROM %ssys.database_query_store_options)",
			db.prefix,
		)
	}
	name := "N'" + strings.ReplaceAll(db.name, "'", "''") + "'"
	selectSQL := queryStoreSelectSQL(
		append(
			slices.Clone(cols),
			queryColumn{
				ColumnMeta: funcapi.ColumnMeta{
					Name: "lastPlan",
				},
				expression: "MAX(CASE WHEN rs.execution_rank = 1 THEN rs.plan_id END)",
			},
		),
		name,
		db.prefix,
		queryHistorySource(db.prefix, hasWaits),
	)
	return fmt.Sprintf(
		"SELECT TOP %d *, %s AS [capturesWaits] FROM (%s) AS combined ORDER BY [%s] DESC;",
		limit, captureMode, selectSQL, sortColumn,
	)
}

// queryHistorySource selects the runtime statistics of the queries that ran between @after and @before.
//
// A row of statistics holds the totals of one plan in one Query Store interval, and its times are the ends of
// executions. A row counts when an execution in it may have run in the timeframe:
//   - The last execution ended at or after the start of the timeframe.
//   - The first execution ended before the end of the timeframe, or it ended later, but the longest execution of the row
//     is so long that it can have started before. That execution can be in any later interval.
//
// The second case adds a whole interval to the totals. Without a margin it would do so for every frequent query when the
// timeframe ends where an interval begins, because some execution always runs at that moment. So the execution must
// have started before @startedBefore, a moment before the end of the timeframe.
func queryHistorySource(prefix string, hasWaits bool) queryStoreSource {
	source := queryStoreSource{
		where: `WHERE rsi.end_time > @after AND rs.last_execution_time >= @after
    AND (
      rs.first_execution_time < @before
      OR DATEDIFF_BIG(MICROSECOND, @startedBefore, rs.first_execution_time) < rs.max_duration
    )`,
		columns: `
         rsi.start_time AS interval_start, rsi.end_time AS interval_end,`,
	}
	if !hasWaits {
		return source
	}

	// The waits have a row per plan, interval, execution type and wait category. They are added up before the join,
	// and count once when the current interval has several rows of runtime statistics.
	const firstOfItsWaits = "ROW_NUMBER() OVER (PARTITION BY rs.plan_id, rs.runtime_stats_interval_id, rs.execution_type ORDER BY rs.runtime_stats_id) = 1"
	source.columns += fmt.Sprintf(`
         CASE WHEN %[1]s THEN ws.wait_ms END AS wait_ms,
         CASE WHEN %[1]s THEN ws.lock_wait_ms END AS lock_wait_ms,
         wsi.runtime_stats_interval_id AS wait_interval_id,`, firstOfItsWaits)
	source.joins = fmt.Sprintf(`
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
  ) AS wsi ON wsi.runtime_stats_interval_id = rs.runtime_stats_interval_id`, prefix)
	return source
}

// queryStoreWaitExpression adds up a wait column. Query Store records only waits that happened, so no row means zero
// or that nothing was captured. It is zero when some query has a wait in every interval of the row, else NULL.
func queryStoreWaitExpression(column string) string {
	return fmt.Sprintf(
		"CASE WHEN SUM(%[1]s) > 0 OR COUNT(rs.wait_interval_id) = COUNT(*) THEN COALESCE(SUM(%[1]s), 0) END",
		column,
	)
}

// addTexts adds the text of the queries and returns the rows, without those of a database that can no longer be read.
// Reading the texts only for the returned rows keeps the long texts of the other queries on the server.
func (r *queryHistoryReader) addTexts(
	ctx context.Context,
	rows []queryHistoryRow,
	cols []queryColumn,
) ([]queryHistoryRow, error) {
	index := slices.IndexFunc(cols, func(c queryColumn) bool { return c.Name == "query" })
	for _, db := range databasesOf(rows) {
		// One character more than the limit, so that a cut text is marked as cut.
		statement := func(plans string) string {
			return fmt.Sprintf(`
SELECT p.plan_id, LEFT(qt.query_sql_text, %[1]d)
FROM %[2]ssys.query_store_plan AS p
INNER JOIN %[2]ssys.query_store_query AS q ON q.query_id = p.query_id
INNER JOIN %[2]ssys.query_store_query_text AS qt ON qt.query_text_id = q.query_text_id
WHERE p.plan_id IN (%[3]s)
OPTION (RECOMPILE);`, maxQueryTextLength+1, db.prefix, plans)
		}
		err := r.scanPlans(ctx, db, rows, statement, func(result *sql.Rows, rowOf map[int64]queryHistoryRow) error {
			var plan int64
			var text sql.NullString
			if err := result.Scan(&plan, &text); err != nil {
				return err
			}
			rowOf[plan].values[index] = strmutil.TruncateText(text.String, maxQueryTextLength)
			return nil
		})
		if err == nil {
			continue
		}
		if err := r.drop(ctx, db, err); err != nil {
			return nil, err
		}
		rows = slices.DeleteFunc(rows, func(row queryHistoryRow) bool { return row.database == db })
	}
	return rows, nil
}

// addConversions tells for each row whether the plan of its last execution converts data types implicitly. The types
// are part of the query text, so the other plans of a query hardly differ. The server searches the text of the plans,
// which costs a tenth of reading them as XML, and sends only the warnings. The cells stay empty when the time is over.
//
// The aggregates have one row each. They make SQL Server unpack and search a plan once instead of once per reference,
// which was ten times slower.
func (r *queryHistoryReader) addConversions(ctx context.Context, rows []queryHistoryRow, cols []queryColumn) error {
	index := slices.IndexFunc(cols, func(c queryColumn) bool { return c.Name == queryHistoryConversionColumn })
	limit := queryHistoryConversionTime
	if deadline, ok := ctx.Deadline(); ok {
		// The rows are complete already, so they must not be lost to the timeout of the request.
		limit = min(limit, time.Until(deadline)/2)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	var errs error
	for _, db := range databasesOf(rows) {
		statement := func(plans string) string {
			return fmt.Sprintf(`
SELECT p.plan_id,
  CASE
    WHEN p.plan_text LIKE N'%%Implicit="1"><ScalarOperator><Identifier><ColumnReference [DT]%%' THEN 1
    WHEN p.plan_text IS NOT NULL THEN 0
  END,
  SUBSTRING(p.plan_text, w.first, NULLIF(CHARINDEX(N'</Warnings>', p.plan_text, w.first), 0) - w.first)
FROM (
  SELECT plan_id, MAX(query_plan COLLATE Latin1_General_BIN2) AS plan_text
  FROM %ssys.query_store_plan
  WHERE plan_id IN (%s)
  GROUP BY plan_id
) AS p
CROSS APPLY (
  SELECT MAX(v.position) AS first
  FROM (VALUES (NULLIF(CHARINDEX(N'<PlanAffectingConvert', p.plan_text), 0))) AS v(position)
) AS w
OPTION (RECOMPILE);`, db.prefix, plans)
		}
		err := r.scanPlans(ctx, db, rows, statement, func(result *sql.Rows, rowOf map[int64]queryHistoryRow) error {
			var plan int64
			var ofColumn sql.NullBool // NULL when Query Store has no plan text
			var warnings sql.NullString
			if err := result.Scan(&plan, &ofColumn, &warnings); err != nil {
				return err
			}
			if ofColumn.Valid {
				rowOf[plan].values[index] = implicitConversion(ofColumn.Bool, warnings.String)
			}
			return nil
		})
		errs = errors.Join(errs, err)
	}
	return errs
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

// databasesOf returns the databases of rows, in the order of their first row.
func databasesOf(rows []queryHistoryRow) []queryStoreDatabase {
	var databases []queryStoreDatabase
	for _, row := range rows {
		if !slices.Contains(databases, row.database) {
			databases = append(databases, row.database)
		}
	}
	return databases
}

// scanPlans runs statement for the plans of the rows that belong to db, a batch at a time, and calls scan for each row
// of its result.
func (r *queryHistoryReader) scanPlans(
	ctx context.Context,
	db queryStoreDatabase,
	rows []queryHistoryRow,
	statement func(plans string) string,
	scan func(result *sql.Rows, rowOf map[int64]queryHistoryRow) error,
) error {
	rowOf := make(map[int64]queryHistoryRow)
	var plans []string
	for _, row := range rows {
		if row.database == db {
			rowOf[row.planID] = row
			plans = append(plans, strconv.FormatInt(row.planID, 10))
		}
	}
	for batch := range slices.Chunk(plans, queryHistoryPlanBatch) {
		query := statement(strings.Join(batch, ","))
		if err := r.scan(ctx, query, func(result *sql.Rows) error { return scan(result, rowOf) }); err != nil {
			return err
		}
	}
	return nil
}

func (r *queryHistoryReader) scan(ctx context.Context, query string, scan func(*sql.Rows) error) error {
	rows, err := r.store.deps.DB().QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// missingReason tells why one database cannot be read. It is empty when the error is not about the database, but about
// the request or the connection.
func missingReason(ctx context.Context, err error) string {
	var sqlErr mssqlDriver.Error
	if ctx.Err() != nil || !errors.As(err, &sqlErr) {
		return ""
	}
	switch sqlErr.Number {
	case 922, 927, 942, 945, 952, 954, 955:
		return missingNotOnline
	case 924:
		return missingSingleUser
	case 976, 978, 979, 982, 983:
		return missingReplica
	}
	if deniesDatabase(err) {
		return missingPermission
	}
	return fmt.Sprintf("No data from databases that failed with %q", sqlErr.Message)
}

// deniesDatabase reports whether the login may not read a database. Depending on its other grants, SQL Server says that
// the permission is missing or that the login cannot access the database.
func deniesDatabase(err error) bool {
	var sqlErr mssqlDriver.Error
	return isPermissionError(err) || errors.As(err, &sqlErr) && sqlErr.Number == 916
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
