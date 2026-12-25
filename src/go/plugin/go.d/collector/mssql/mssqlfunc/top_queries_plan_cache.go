// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

var (
	// errPlanCacheNotUsable means that the server tells neither the hash nor the calls of a query.
	errPlanCacheNotUsable = errors.New(
		"top-queries found no usable query statistics source: this server exposes neither Query Store nor a plan cache " +
			"with per-query hashes (sys.dm_exec_query_stats.query_hash, SQL Server 2008 and later)",
	)
	errPlanCacheRead = errors.New("failed to read the plan cache")
)

// planCache reads the statistics of the plans that SQL Server has in memory. They cover all databases.
type planCache struct {
	deps Deps

	columnsMu     sync.RWMutex
	cachedColumns map[string]bool // of sys.dm_exec_query_stats
}

func newPlanCache(deps Deps) *planCache {
	return &planCache{
		deps: deps,
	}
}

// columns returns the columns of table that this release has. The view grew over time: rows in 2008 R2 SP1, degree of
// parallelism in 2016.
func (c *planCache) columns(ctx context.Context, table []queryColumn) ([]queryColumn, error) {
	names, err := c.columnNames(ctx)
	if err != nil {
		return nil, err
	}
	// The hash identifies a query, and every average needs the calls.
	if !names["query_hash"] || !names["execution_count"] {
		return nil, errPlanCacheNotUsable
	}
	return slices.DeleteFunc(slices.Clone(table), func(col queryColumn) bool {
		return !col.identity && !names[col.cacheColumn]
	}), nil
}

// queryPlanCacheColumns discovers which sys.dm_exec_query_stats columns this release has.
// The DMV exists since SQL Server 2005 but gained columns over time, so top-queries probes
// it instead of gating on a version number.
const queryPlanCacheColumns = `SELECT TOP 0 * FROM sys.dm_exec_query_stats`

// columnNames returns the lower-case names of the columns of sys.dm_exec_query_stats.
func (c *planCache) columnNames(ctx context.Context) (map[string]bool, error) {
	c.columnsMu.RLock()
	cached := c.cachedColumns
	c.columnsMu.RUnlock()
	if cached != nil {
		return cached, nil
	}

	rows, err := c.deps.DB().QueryContext(ctx, queryPlanCacheColumns)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errPlanCacheRead, err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errPlanCacheRead, err)
	}
	names := make(map[string]bool, len(columns))
	for _, name := range columns {
		names[strings.ToLower(name)] = true
	}

	c.columnsMu.Lock()
	defer c.columnsMu.Unlock()
	if c.cachedColumns == nil {
		c.cachedColumns = names
	}
	return c.cachedColumns, nil
}

// read returns the queries with the highest values of the sort column, highest first. Days limits them to queries that
// ran in the last days, and is zero for no limit.
func (c *planCache) read(
	ctx context.Context,
	cols []queryColumn,
	sort string,
	days, limit int,
) ([]queryTableRow, error) {
	result, err := c.deps.DB().QueryContext(ctx, planCacheSQL(cols, sort, days, limit))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errPlanCacheRead, err)
	}
	defer result.Close()
	data, err := scanQueryColumns(result, cols, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errPlanCacheRead, err)
	}
	hash := queryColumnIndex(cols, queryColumnHash)
	rows := make([]queryTableRow, len(data))
	for i, values := range data {
		rows[i] = queryTableRow{
			values:    values,
			id:        fmt.Sprintf("query:%v", values[hash]),
			statement: noStatementID,
		}
	}
	return rows, nil
}

// planCacheExpressions selects the columns. The plan cache has running totals. An average multiplies by 1.0, because
// SQL Server would cut the result of two integers.
func planCacheExpressions(cols []queryColumn) []string {
	expressions := make([]string, len(cols))
	for i, col := range cols {
		var expression string
		switch {
		case col.id == queryColumnHash:
			expression = "CONVERT(VARCHAR(64), qs.query_hash, 1)"
		case col.id == queryColumnText:
			expression = "MIN(qs.query_sql_text)"
		case col.id == queryColumnDatabase:
			expression = "MIN(qs.database_name)"
		case col.aggregate == aggregateTotal:
			expression = col.inMilliseconds(fmt.Sprintf("SUM(qs.%s)", col.cacheColumn))
		case col.aggregate == aggregateAverage:
			average := col.inMilliseconds(fmt.Sprintf("SUM(qs.%s) * 1.0 / SUM(qs.execution_count)", col.cacheColumn))
			expression = fmt.Sprintf("CASE WHEN SUM(qs.execution_count) > 0 THEN %s ELSE 0 END", average)
		default:
			expression = col.valueExpression("qs", col.cacheColumn)
		}
		expressions[i] = fmt.Sprintf("%s AS [%s]", expression, col.id)
	}
	return expressions
}

// planCacheSQL adds up the cached plans of each query hash. The text of a query is in the plan, so it has to be found
// before the plans are grouped. The time limit comes first, so that SQL Server does not read the text of old plans. The
// plan cache does not know when a query ran before its last execution.
func planCacheSQL(cols []queryColumn, sort string, days, limit int) string {
	ranLately := ""
	if days > 0 {
		// last_execution_time is in the time zone of the server, as is GETDATE().
		ranLately = fmt.Sprintf("AND qs.last_execution_time >= DATEADD(day, -%d, GETDATE())", days)
	}
	return fmt.Sprintf(`
SELECT TOP %d
  %s
FROM (
    SELECT qs.*,
           ROW_NUMBER() OVER (
             PARTITION BY qs.query_hash
             ORDER BY qs.last_execution_time DESC, qs.plan_handle, qs.statement_start_offset
           ) AS execution_rank,
           DB_NAME(qt.dbid) AS database_name,
           -- The offsets count UTF-16 bytes. Slice in code units, then aggregate in the database collation.
           SUBSTRING(qt.text COLLATE Latin1_General_100_BIN2,
                     (qs.statement_start_offset / 2) + 1,
                     ((CASE qs.statement_end_offset
                         WHEN -1 THEN DATALENGTH(qt.text)
                         ELSE qs.statement_end_offset
                       END - qs.statement_start_offset) / 2) + 1) COLLATE DATABASE_DEFAULT AS query_sql_text
    FROM sys.dm_exec_query_stats AS qs
    CROSS APPLY sys.dm_exec_sql_text(qs.sql_handle) AS qt
    WHERE (DB_NAME(qt.dbid) IS NULL OR DB_NAME(qt.dbid) NOT IN ('master', 'tempdb', 'model', 'msdb'))
    %s
) AS qs
GROUP BY qs.query_hash
ORDER BY [%s] DESC;
`, limit, strings.Join(planCacheExpressions(cols), ",\n  "), ranLately, sort)
}
