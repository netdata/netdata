// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// errQueryStoreNotEnabled marks a configuration state, not a failure: the server supports
// Query Store but no user database has it turned on.
var errQueryStoreNotEnabled = errors.New("Query Store is not enabled on any user database that the monitoring login can read")

// sqlUnixEpoch has no quotes, so it also fits into the statement that is built as a string.
const sqlUnixEpoch = "DATETIMEOFFSETFROMPARTS(1970, 1, 1, 0, 0, 0, 0, 0, 0, 7)"

// queryStoreDatabases selects the user databases to read. One that cannot be opened fails the whole statement, so it
// leaves out databases that are not online, that another session holds in single-user mode, and that are on an Always On
// secondary this login cannot read. Any other database the login has no user in stays in and fails with a permission
// error, which tells the operator what to grant. The secondary is the exception, because SQL Server does not tell there
// whether the replica refuses reads or only the user is missing.
// READPAST leaves out a database that is being created. Without it the read waits until CREATE DATABASE ends.
const queryStoreDatabases = `
FROM sys.databases WITH (READPAST)
WHERE is_query_store_on = 1
  AND state_desc = 'ONLINE'
  AND name NOT IN ('master', 'tempdb', 'model', 'msdb')
  AND (HAS_DBACCESS(name) = 1 OR (
    user_access_desc = 'MULTI_USER'
    AND (replica_id IS NULL OR CONVERT(NVARCHAR(60), DATABASEPROPERTYEX(name, 'Updateability')) <> N'READ_ONLY')
  ))`

// queryStoreSource tells which runtime statistics (rs) to aggregate and what else each of their rows carries.
// The zero value selects all history.
type queryStoreSource struct {
	where   string // condition on the runtime statistics and their intervals (rsi)
	columns string // more columns of each row, each one followed by a comma
	joins   string // joins that columns need
}

func queryStoreLastDays(days int) queryStoreSource {
	return queryStoreSource{
		where: fmt.Sprintf("WHERE rsi.start_time >= DATEADD(day, -%d, GETUTCDATE())", days),
	}
}

// queryStore reads Query Store across the user databases of the instance.
// What the server supports does not change while it is connected, so it is probed once. Each
// probe has its own lock so they cannot block each other on the database round trip.
type queryStore struct {
	deps Deps

	supportedMu     sync.RWMutex
	cachedSupported *bool // nil until the capability probe has run
	columnsMu       sync.RWMutex
	cachedColumns   map[string]bool
	waitsMu         sync.RWMutex
	cachedWaits     *bool // nil until the capability probe has run
}

func newQueryStore(deps Deps) *queryStore {
	return &queryStore{
		deps: deps,
	}
}

// supported reports whether this instance exposes Query Store.
//
// It deliberately does NOT compare ProductVersion: Azure SQL Database reports 12.x while
// being newer than SQL Server 2016, so a "major < 13" test would wrongly report it as
// unsupported. Probing the catalog is version-proof, and it also fails closed on servers
// whose version string cannot be parsed.
func (s *queryStore) supported(ctx context.Context) (bool, error) {
	if s.deps.ServerInfo().AzureSQLDatabase {
		return true, nil
	}

	s.supportedMu.RLock()
	cached := s.cachedSupported
	s.supportedMu.RUnlock()
	if cached != nil {
		return *cached, nil
	}

	var count int
	if err := s.deps.DB().QueryRowContext(ctx, queryQueryStoreSupported).Scan(&count); err != nil {
		return false, err
	}

	supported := count > 0
	s.supportedMu.Lock()
	defer s.supportedMu.Unlock()
	if s.cachedSupported == nil {
		s.cachedSupported = &supported
	}
	return *s.cachedSupported, nil
}

// sampleDatabase returns one database with Query Store on, or errQueryStoreNotEnabled when there is none.
func (s *queryStore) sampleDatabase(ctx context.Context) (string, error) {
	query := "SELECT TOP 1 name" + queryStoreDatabases
	if s.deps.ServerInfo().AzureSQLDatabase {
		query = `
			SELECT DB_NAME()
			FROM sys.database_query_store_options
			WHERE actual_state IN (1, 2, 4)
		`
	}
	var name string
	if err := s.deps.DB().QueryRowContext(ctx, query).Scan(&name); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(err, sql.ErrNoRows) {
			return "", errQueryStoreNotEnabled
		}
		return "", fmt.Errorf("failed to find database with Query Store: %w", err)
	}
	return name, nil
}

// columns returns the lower-case column names of sys.query_store_runtime_stats, or
// errQueryStoreNotEnabled when no user database has Query Store on.
func (s *queryStore) columns(ctx context.Context) (map[string]bool, error) {
	// Enablement may change between requests even though the column schema is cached.
	sampleDB, err := s.sampleDatabase(ctx)
	if err != nil {
		return nil, err
	}
	prefix := ""
	if !s.deps.ServerInfo().AzureSQLDatabase {
		prefix = databasePrefix(sampleDB)
	}
	columns, err := s.databaseColumns(ctx, prefix)
	if err != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("failed to query Query Store columns from %s: %w", sampleDB, err)
	}
	return columns, err
}

// databaseColumns returns the lower-case column names of sys.query_store_runtime_stats in the database of prefix.
func (s *queryStore) databaseColumns(ctx context.Context, prefix string) (map[string]bool, error) {
	s.columnsMu.RLock()
	cached := s.cachedColumns
	s.columnsMu.RUnlock()
	if cached != nil {
		return cached, nil
	}

	query := fmt.Sprintf("SELECT TOP 0 * FROM %ssys.query_store_runtime_stats", prefix)
	rows, err := s.deps.DB().QueryContext(ctx, query)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	defer rows.Close()

	names, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("failed to get column names: %w", err)
	}
	if len(names) == 0 {
		return nil, errors.New("no columns found in sys.query_store_runtime_stats")
	}
	columns := make(map[string]bool, len(names))
	for _, name := range names {
		columns[strings.ToLower(name)] = true
	}

	s.columnsMu.Lock()
	defer s.columnsMu.Unlock()
	if s.cachedColumns == nil {
		s.cachedColumns = columns
	}
	return s.cachedColumns, nil
}

// hasWaits reports whether this instance has sys.query_store_wait_stats, which SQL Server 2017 added.
func (s *queryStore) hasWaits(ctx context.Context) (bool, error) {
	s.waitsMu.RLock()
	cached := s.cachedWaits
	s.waitsMu.RUnlock()
	if cached != nil {
		return *cached, nil
	}

	var count int
	if err := s.deps.DB().QueryRowContext(ctx, queryQueryStoreHasWaits).Scan(&count); err != nil {
		return false, err
	}

	hasWaits := count > 0
	s.waitsMu.Lock()
	defer s.waitsMu.Unlock()
	if s.cachedWaits == nil {
		s.cachedWaits = &hasWaits
	}
	return *s.cachedWaits, nil
}

// unixMilliseconds converts a DATETIMEOFFSET expression.
func unixMilliseconds(expression string) string {
	return fmt.Sprintf("DATEDIFF_BIG(MILLISECOND, %s, %s)", sqlUnixEpoch, expression)
}

// databasePrefix returns what precedes the schema of an object in another database.
func databasePrefix(name string) string {
	return "[" + strings.ReplaceAll(name, "]", "]]") + "]."
}

// buildSQL returns the statement that lists the limit highest queries of all databases by sortColumn.
func (s *queryStore) buildSQL(cols []queryColumn, sortColumn string, source queryStoreSource, limit int) string {
	if s.deps.ServerInfo().AzureSQLDatabase {
		selectSQL := queryStoreSelectSQL(cols, "DB_NAME()", "", source)
		return fmt.Sprintf("SELECT TOP %d * FROM (%s) AS combined ORDER BY [%s] DESC;", limit, selectSQL, sortColumn)
	}

	selectSQL := queryStoreSelectSQL(cols, "N' + QUOTENAME(name, '''') + N'", "' + QUOTENAME(name) + N'.", source)
	return fmt.Sprintf(`
DECLARE @sql NVARCHAR(MAX) = N'';

SELECT @sql = @sql +
    CASE WHEN @sql = N'' THEN N'' ELSE N' UNION ALL ' END +
    N'%s'%s;

IF @sql = N''
BEGIN
    RAISERROR('No databases have Query Store enabled', 16, 1);
    RETURN;
END

SET @sql = N'SELECT TOP %d * FROM (' + @sql + N') AS combined ORDER BY [%s] DESC';
EXEC sp_executesql @sql;
`, selectSQL, queryStoreDatabases, limit, sortColumn)
}

// queryStoreSelectSQL aggregates the history of one database that source selects, one row per query.
func queryStoreSelectSQL(cols []queryColumn, dbNameExpr, prefix string, source queryStoreSource) string {
	selectExpr := strings.Join(queryStoreSelectExpressions(cols, dbNameExpr, prefix), ",\n  ")
	// Canonicalize equal texts only for queries with matching history. The history sort
	// then carries numeric IDs instead of repeated nvarchar(max) values through exchanges.
	return fmt.Sprintf(`SELECT
  %s
FROM (
  SELECT rs.*, q.query_hash, q.query_text_id,%s
         ROW_NUMBER() OVER (
           PARTITION BY q.query_hash, q.query_text_id
           ORDER BY rs.last_execution_time DESC, rs.runtime_stats_id DESC
         ) AS execution_rank
  FROM (
    SELECT q.query_id, q.query_hash,
           MIN(q.query_text_id) OVER (PARTITION BY q.query_hash, qt.query_sql_text) AS query_text_id
    FROM %ssys.query_store_query q
    INNER JOIN %ssys.query_store_query_text qt ON q.query_text_id = qt.query_text_id
    WHERE q.query_id IN (
      SELECT p.query_id
      FROM %ssys.query_store_plan p
      INNER JOIN %ssys.query_store_runtime_stats rs ON p.plan_id = rs.plan_id
      INNER JOIN %ssys.query_store_runtime_stats_interval rsi ON rs.runtime_stats_interval_id = rsi.runtime_stats_interval_id
      %s
    )
  ) AS q
  INNER JOIN %ssys.query_store_plan p ON q.query_id = p.query_id
  INNER JOIN %ssys.query_store_runtime_stats rs ON p.plan_id = rs.plan_id
  INNER JOIN %ssys.query_store_runtime_stats_interval rsi ON rs.runtime_stats_interval_id = rsi.runtime_stats_interval_id%s
  %s
) AS rs
GROUP BY rs.query_hash, rs.query_text_id`,
		selectExpr, source.columns, prefix, prefix, prefix, prefix, prefix, source.where,
		prefix, prefix, prefix, source.joins, source.where)
}

func queryStoreSelectExpressions(cols []queryColumn, dbNameExpr, prefix string) []string {
	var selectParts []string

	for _, col := range cols {
		var expr string
		switch {
		case col.expression != "":
			expr = fmt.Sprintf("%s AS [%s]", col.expression, col.Name)
		case col.IsIdentity:
			switch col.Name {
			case "queryHash":
				expr = fmt.Sprintf("CONVERT(VARCHAR(64), rs.query_hash, 1) AS [%s]", col.Name)
			case "query":
				expr = fmt.Sprintf("(SELECT qt.query_sql_text FROM %ssys.query_store_query_text qt WHERE qt.query_text_id = rs.query_text_id) AS [%s]", prefix, col.Name)
			case "database":
				expr = fmt.Sprintf("%s AS [%s]", dbNameExpr, col.Name)
			}
		case col.Type == funcapi.FieldTypeTimestamp:
			aggFunc := "MAX"
			if strings.HasPrefix(col.DBColumn, "first_") {
				aggFunc = "MIN"
			}
			expr = fmt.Sprintf("%s AS [%s]", unixMilliseconds(fmt.Sprintf("%s(rs.%s)", aggFunc, col.DBColumn)), col.Name)
		case col.Name == "calls":
			expr = fmt.Sprintf("SUM(rs.count_executions) AS [%s]", col.Name)
		case col.Name == "totalTime":
			expr = fmt.Sprintf("SUM(rs.avg_duration * rs.count_executions) / 1000.0 AS [%s]", col.Name)
		case col.NeedsAvg && col.IsMicroseconds:
			expr = fmt.Sprintf("CASE WHEN SUM(rs.count_executions) > 0 THEN SUM(rs.%s * rs.count_executions) / SUM(rs.count_executions) / 1000.0 ELSE 0 END AS [%s]", col.DBColumn, col.Name)
		case col.NeedsAvg:
			expr = fmt.Sprintf("CASE WHEN SUM(rs.count_executions) > 0 THEN SUM(rs.%s * rs.count_executions) / SUM(rs.count_executions) ELSE 0 END AS [%s]", col.DBColumn, col.Name)
		case strings.HasPrefix(col.DBColumn, "last_"):
			expr = lastValueExpression(col, "rs", col.DBColumn)
		case strings.HasPrefix(col.DBColumn, "stdev_"):
			expr = queryStoreDeviationExpression(col)
		case col.IsMicroseconds:
			aggFunc := "MAX"
			if strings.HasPrefix(col.DBColumn, "min_") {
				aggFunc = "MIN"
			}
			expr = fmt.Sprintf("%s(rs.%s) / 1000.0 AS [%s]", aggFunc, col.DBColumn, col.Name)
		default:
			aggFunc := "MAX"
			if strings.HasPrefix(col.DBColumn, "min_") {
				aggFunc = "MIN"
			}
			expr = fmt.Sprintf("%s(rs.%s) AS [%s]", aggFunc, col.DBColumn, col.Name)
		}
		if expr != "" {
			selectParts = append(selectParts, expr)
		}
	}
	return selectParts
}

// queryStoreDeviationExpression combines the deviations of the aggregated rows. Each one measures the distance to the
// average of its own row, so the distance between those averages has to be added. Rounding can leave a tiny negative
// variance, which SQRT rejects.
func queryStoreDeviationExpression(col queryColumn) string {
	const calls = "NULLIF(SUM(rs.count_executions), 0)"
	stdev, avg := "rs."+col.DBColumn, "rs.avg_"+strings.TrimPrefix(col.DBColumn, "stdev_")
	expr := fmt.Sprintf(
		"SQRT(ABS(SUM((%[1]s * %[1]s + %[2]s * %[2]s) * rs.count_executions) / %[3]s - SQUARE(SUM(%[2]s * rs.count_executions) / %[3]s)))",
		stdev, avg, calls,
	)
	if col.IsMicroseconds {
		expr += " / 1000.0"
	}
	return fmt.Sprintf("%s AS [%s]", expr, col.Name)
}
