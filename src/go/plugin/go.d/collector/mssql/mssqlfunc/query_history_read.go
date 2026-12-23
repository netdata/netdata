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

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlquery"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const (
	queryHistoryConversionColumn = "implicitConversion"

	// queryStoreWaitColumn is the column of sys.query_store_wait_stats that the wait columns need.
	queryStoreWaitColumn = "total_query_wait_time_ms"

	// queryHistoryLateMoment is the most that an execution must have run inside the timeframe to be listed when it
	// finished after it. See queryHistorySQL.
	queryHistoryLateMoment = time.Minute

	// queryHistoryConversionTime limits the search for implicit conversions. It reads the plans, which can be large.
	queryHistoryConversionTime = 5 * time.Second

	// One batch for the default limit. Larger limits still stay below SQL Server's
	// 2100 parameters per statement, even with one parameter per plan.
	queryHistoryPlanBatch = 500
)

// Reasons why the data of a database is missing. The names of the databases follow.
const (
	missingNotOnline  = "No data from databases that are not online"
	missingSingleUser = "No data from databases in single-user mode that the monitoring login cannot open"
	missingPermission = "Cannot read Query Store. Check the monitoring login's database access and permissions"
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

// Keep each notice within the query cell budget. Split only between names,
// repeating the reason so each row is meaningful on its own.
func (m missingData) texts() []string {
	var texts []string
	for _, d := range m {
		// A server error message may itself be longer than a query cell.
		longest := 0
		for _, name := range d.names {
			longest = max(longest, len(name))
		}
		reason := strmutil.TruncateText(d.reason, maxQueryTextLength-len(": ")-longest)
		var line strings.Builder
		for _, name := range d.names {
			if line.Len() > 0 && line.Len()+len(", ")+len(name) > maxQueryTextLength {
				texts = append(texts, line.String())
				line.Reset()
			}
			if line.Len() == 0 {
				line.WriteString(reason)
				line.WriteString(": ")
			} else {
				line.WriteString(", ")
			}
			line.WriteString(name)
		}
		texts = append(texts, line.String())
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
	return rows, nil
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

// queryHistorySQL returns a complete local ranking, including query text. A database
// can only displace rows from other databases once its whole result has been read.
func queryHistorySQL(db queryStoreDatabase, cols []queryColumn, hasWaits bool, sortColumn string, limit int) string {
	name := "N'" + strings.ReplaceAll(db.name, "'", "''") + "'"
	expressions := queryStoreSelectExpressions(cols, name, db.prefix)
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
	return fmt.Sprintf(`SELECT TOP %[1]d
  %[2]s,
  MAX(CASE WHEN rs.execution_rank = 1 THEN rs.plan_id END) AS [lastPlan],
  %[3]s AS [capturesWaits]
FROM (
  SELECT rs.*, q.query_hash, qt.query_sql_text,%[4]s
         ROW_NUMBER() OVER (
           PARTITION BY q.query_hash, qt.query_sql_text
           ORDER BY rs.last_execution_time DESC, rs.runtime_stats_id DESC
         ) AS execution_rank
  FROM (
    SELECT rs.*, eligible.start_time AS interval_start, eligible.end_time AS interval_end,
           ROW_NUMBER() OVER (
             PARTITION BY rs.plan_id, rs.runtime_stats_interval_id, rs.execution_type
             ORDER BY rs.runtime_stats_id
           ) AS fragment
    FROM (
      SELECT s.plan_id, s.runtime_stats_interval_id, s.execution_type,
             MIN(i.start_time) AS start_time, MAX(i.end_time) AS end_time
      FROM %[5]ssys.query_store_runtime_stats_interval i
      INNER JOIN %[5]ssys.query_store_runtime_stats s ON s.runtime_stats_interval_id = i.runtime_stats_interval_id
      WHERE i.end_time > @after
      GROUP BY s.plan_id, s.execution_type, s.runtime_stats_interval_id
      HAVING MAX(s.last_execution_time) >= @after
        AND (MIN(s.first_execution_time) < @before
          OR DATEDIFF_BIG(MICROSECOND, @startedBefore, MIN(s.first_execution_time)) < MAX(s.max_duration))
    ) AS eligible
    INNER JOIN %[5]ssys.query_store_runtime_stats rs ON rs.plan_id = eligible.plan_id
      AND rs.execution_type = eligible.execution_type
      AND rs.runtime_stats_interval_id = eligible.runtime_stats_interval_id
  ) AS rs
  INNER JOIN %[5]ssys.query_store_plan p ON p.plan_id = rs.plan_id
  INNER JOIN %[5]ssys.query_store_query q ON q.query_id = p.query_id
  INNER JOIN %[5]ssys.query_store_query_text qt ON qt.query_text_id = q.query_text_id%[6]s
) AS rs
GROUP BY rs.query_hash, rs.query_sql_text
ORDER BY [%[7]s] DESC;`, limit, strings.Join(expressions, ",\n  "), captureMode, waitColumns, db.prefix, waitJoins, sortColumn)
}

// queryStoreWaitExpression adds up a wait column. Query Store records only waits that happened, so no row means zero
// or that nothing was captured. It is zero when some query has a wait in every interval of the row, else NULL.
func queryStoreWaitExpression(column string) string {
	return fmt.Sprintf(
		"CASE WHEN SUM(%[1]s) > 0 OR COUNT(rs.wait_interval_id) = COUNT(*) THEN COALESCE(SUM(%[1]s), 0) END",
		column,
	)
}

// addConversions tells for each row whether the plan of its last execution converts data types implicitly. The types
// are part of the query text, so the other plans of a query hardly differ. The server searches the text of the plans,
// which costs a tenth of reading them as XML, and sends only the warnings. The cells stay empty when the time is over.
func (r *queryHistoryReader) addConversions(ctx context.Context, rows []queryHistoryRow, cols []queryColumn) error {
	index := slices.IndexFunc(cols, func(c queryColumn) bool { return c.Name == queryHistoryConversionColumn })
	limit := queryHistoryConversionTime
	if deadline, ok := ctx.Deadline(); ok {
		// The rows are complete already, so they must not be lost to the timeout of the request.
		limit = min(limit, time.Until(deadline)/2)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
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
		for batch := range slices.Chunk(byDatabase[db], queryHistoryPlanBatch) {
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
	params := make([]string, len(batch))
	args := make([]any, len(batch))
	for i, row := range batch {
		rowOf[row.planID] = row
		params[i] = "@p" + strconv.Itoa(i+1)
		args[i] = row.planID
	}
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
) AS w;`, db.prefix, strings.Join(params, ","))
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
	if isPermissionError(err) {
		return missingPermission
	}
	return fmt.Sprintf("No data from databases that failed with %q", sqlErr.Message)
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
