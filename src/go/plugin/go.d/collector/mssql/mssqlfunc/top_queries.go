// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	topQueriesMethodID = "top-queries"
	topQueriesNoSource = "top-queries found no usable query statistics source: this server exposes neither Query Store nor a plan cache with per-query hashes (sys.dm_exec_query_stats.query_hash, SQL Server 2008 and later)"

	topQueriesHelpQueryStore = "Top SQL queries from Query Store. WARNING: Query text may contain unmasked literals (potential PII)."
	topQueriesHelpPlanCache  = "Top SQL queries from the plan cache (sys.dm_exec_query_stats), used because Query Store is unavailable or disabled on this server. Statistics cover only plans that are cached right now and are lost on restart, recompilation or cache eviction, so they are not query history. WARNING: Query text may contain unmasked literals (potential PII)."
)

// errTopQueriesNoSource means neither statistics source can answer, which is the only
// remaining terminal unavailable state for top-queries.
var errTopQueriesNoSource = errors.New(topQueriesNoSource)

func topQueriesFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             topQueriesMethodID,
		Name:           "Top Queries",
		UpdateEvery:    10,
		Help:           "Top SQL queries from Query Store, or from the plan cache when Query Store is unavailable. WARNING: Query text may contain unmasked literals (potential PII).",
		RequireCloud:   true,
		RequiredParams: []funcapi.ParamConfig{funcapi.BuildSortParam(queryColumns)},
	}
}

// topQueriesStatementColumn is one query ID of the row, for the link to Query Plan.
var topQueriesStatementColumn = queryColumn{
	ColumnMeta: funcapi.ColumnMeta{
		Name: statementIDColumn,
		Type: funcapi.FieldTypeInteger,
	},
	IsIdentity: true,
	expression: "MIN(rs.query_id)",
}

// funcTopQueries implements funcapi.MethodHandler for MSSQL top-queries.
// All function-related logic is encapsulated here, keeping Collector focused on metrics collection.
type funcTopQueries struct {
	router *router

	planCacheColsMu sync.RWMutex
	planCacheCols   map[string]bool // cached column names of sys.dm_exec_query_stats
}

func newFuncTopQueries(r *router) *funcTopQueries {
	return &funcTopQueries{
		router: r,
	}
}

// Compile-time interface check.
var _ funcapi.MethodHandler = (*funcTopQueries)(nil)

// MethodParams implements funcapi.MethodHandler.
func (f *funcTopQueries) MethodParams(ctx context.Context, method string) ([]funcapi.ParamConfig, error) {
	if f.router.deps.DB() == nil {
		return nil, fmt.Errorf("collector is still initializing")
	}
	switch method {
	case topQueriesMethodID:
		paramsCtx, cancel := context.WithTimeout(ctx, f.router.cfg.topQueriesTimeout().value)
		defer cancel()
		if err := f.router.deps.EnsureServerInfo(paramsCtx, f.router.deps.DB()); err != nil {
			// Handle owns the final 499/500/504 response classification.
			return nil, nil
		}
		return f.methodParams(paramsCtx)
	default:
		return nil, fmt.Errorf("unknown method: %s", method)
	}
}

// Handle implements funcapi.MethodHandler.
func (f *funcTopQueries) Handle(ctx context.Context, method string, params funcapi.ResolvedParams) *funcapi.FunctionResponse {
	switch method {
	case topQueriesMethodID:
		r := f.router
		return r.runFunction(ctx, r.deps.DB(), r.cfg.topQueriesTimeout(), func(queryCtx context.Context) *funcapi.FunctionResponse {
			return f.collectData(queryCtx, params.Column(paramSort))
		})
	default:
		return funcapi.NotFoundResponse(method)
	}
}

// Cleanup implements funcapi.MethodHandler.
func (f *funcTopQueries) Cleanup(ctx context.Context) {}

func (f *funcTopQueries) methodParams(ctx context.Context) ([]funcapi.ParamConfig, error) {
	if f.router.cfg.TopQueries.Disabled {
		return nil, fmt.Errorf("top-queries function disabled in configuration")
	}
	source, availableCols, err := f.resolveTopQueriesSource(ctx)
	if err != nil {
		if errors.Is(err, errTopQueriesNoSource) {
			return nil, err
		}
		// Let Handle classify transient discovery failures as 499/500/504. Job Manager
		// maps MethodParams errors to 503 before the handler can preserve that distinction.
		return nil, nil
	}

	cols := availableQueryColumns(queryColumns, source, availableCols)
	if len(cols) == 0 {
		return nil, errTopQueriesNoSource
	}

	return []funcapi.ParamConfig{funcapi.BuildSortParam(cols)}, nil
}

func (f *funcTopQueries) collectData(ctx context.Context, sortColumn string) *funcapi.FunctionResponse {
	if f.router.cfg.TopQueries.Disabled {
		return funcapi.UnavailableResponse("top-queries function has been disabled in configuration")
	}
	timeout := f.router.cfg.topQueriesTimeout()
	source, availableCols, err := f.resolveTopQueriesSource(ctx)
	if err != nil {
		if response := timeout.contextError(ctx, err); response != nil {
			return response
		}
		if isPermissionError(err) {
			return funcapi.ErrorResponse(403, "%s", f.router.topQueriesPermissionMessage())
		}
		if errors.Is(err, errTopQueriesNoSource) {
			return funcapi.UnavailableResponse(topQueriesNoSource)
		}
		return &funcapi.FunctionResponse{
			Status:  500,
			Message: fmt.Sprintf("failed to detect a query statistics source: %v", err),
		}
	}

	cols := availableQueryColumns(queryColumns, source, availableCols)
	if len(cols) == 0 {
		return funcapi.UnavailableResponse(topQueriesNoSource)
	}

	validatedSortColumn := resolveSortColumn(sortColumn, cols)
	if source == statsSourceQueryStore {
		cols = append(cols, topQueriesStatementColumn)
	}

	timeWindowDays := f.router.cfg.topQueriesTimeWindowDays()
	limit := f.router.cfg.topQueriesLimit()
	query := f.buildTopQueriesSQL(source, cols, validatedSortColumn, timeWindowDays, limit)

	rows, err := f.router.deps.DB().QueryContext(ctx, query)
	if err != nil {
		if response := timeout.contextError(ctx, err); response != nil {
			return response
		}
		if isPermissionError(err) {
			return funcapi.ErrorResponse(403, "%s", f.router.topQueriesPermissionMessage())
		}
		colIDs := make([]string, len(cols))
		for i, col := range cols {
			colIDs[i] = col.Name
		}
		return &funcapi.FunctionResponse{
			Status:  500,
			Message: fmt.Sprintf("query failed: %v (sort: %s, detected cols: %v)", err, validatedSortColumn, colIDs),
		}
	}
	defer rows.Close()

	data, err := scanQueryRows(rows, cols)
	if err != nil {
		if response := timeout.contextError(ctx, err); response != nil {
			return response
		}
		return &funcapi.FunctionResponse{
			Status:  500,
			Message: err.Error(),
		}
	}

	errorStatus, errorDetails := f.router.collectMSSQLErrorDetails(ctx)
	// Plan attribution reads Query Store plan XML, so it has nothing to answer with when
	// the plan cache is the source. Its columns stay empty, as they already do whenever
	// the attribution query fails.
	var planOpsByDB map[string]map[string]mssqlPlanOps
	if source == statsSourceQueryStore {
		planOpsByDB = f.router.collectMSSQLPlanOps(ctx, data, cols)
	}
	if response := timeout.contextError(ctx, ctx.Err()); response != nil {
		return response
	}
	extraCols := []queryColumn{statsSourceColumn(source)}
	extraCols = append(extraCols, mssqlErrorAttributionColumns()...)
	extraCols = append(extraCols, mssqlPlanAttributionColumns()...)

	queryIdx := -1
	queryHashIdx := -1
	dbIdx := -1
	statementIdx := -1
	for i, col := range cols {
		switch col.Name {
		case "query":
			queryIdx = i
		case "queryHash":
			queryHashIdx = i
		case "database":
			dbIdx = i
		case statementIDColumn:
			statementIdx = i
		}
	}

	for i := range data {
		status := errorStatus
		var errRow mssqlErrorRow
		if errorStatus == mssqlErrorAttrEnabled {
			found := false
			if queryHashIdx >= 0 && queryHashIdx < len(data[i]) {
				queryHash := rowString(data[i][queryHashIdx])
				if queryHash != "" {
					if row, ok := errorDetails[queryHash]; ok {
						status = mssqlErrorAttrEnabled
						errRow = row
						found = true
					}
				}
			}
			if !found && queryIdx >= 0 && queryIdx < len(data[i]) {
				queryText := normalizeSQLText(rowString(data[i][queryIdx]))
				if queryText != "" {
					if row, ok := errorDetails[queryText]; ok {
						status = mssqlErrorAttrEnabled
						errRow = row
						found = true
					}
				}
			}
			if !found {
				status = mssqlErrorAttrNoData
			}
		}

		var hashMatch, mergeJoin, nestedLoops, sorts any
		if dbIdx >= 0 && dbIdx < len(data[i]) && queryHashIdx >= 0 && queryHashIdx < len(data[i]) {
			dbName := rowString(data[i][dbIdx])
			queryHash := rowString(data[i][queryHashIdx])
			if dbName != "" && queryHash != "" {
				if opsByHash, ok := planOpsByDB[dbName]; ok {
					if ops, ok := opsByHash[queryHash]; ok {
						hashMatch = ops.HashMatch
						mergeJoin = ops.MergeJoin
						nestedLoops = ops.NestedLoops
						sorts = ops.Sorts
					}
				}
			}
		}

		var errNo any
		if errRow.ErrorNumber != nil {
			errNo = *errRow.ErrorNumber
		}
		var errState any
		if errRow.ErrorState != nil {
			errState = *errRow.ErrorState
		}
		data[i] = append(data[i],
			string(source),
			status,
			errNo,
			errState,
			nullableString(rowString(errRow.Message)),
			hashMatch,
			mergeJoin,
			nestedLoops,
			sorts,
		)
	}
	cols = append(cols, extraCols...)

	sortParam := funcapi.BuildSortParam(cols)
	cs := queryColumnSet(decorateQueryColumns(cols))
	columns := cs.BuildColumns()
	var links []funcapi.RowLink
	if statementIdx >= 0 {
		for _, row := range data {
			statement := queryStoreStatement{
				database: rowString(row[dbIdx]),
				queryID:  row[statementIdx].(int64),
			}
			row[statementIdx] = statement.optionID()
		}
		columns[statementIDColumn] = linkColumn(statementIdx, "Statement ID")
		links = f.router.queryPlanLink("Query Plan", "Show the plans of this query", "")
	}

	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              topQueriesHelp(source),
		Columns:           columns,
		Data:              data,
		DefaultSortColumn: defaultSortColumn(sortParam),
		RequiredParams:    []funcapi.ParamConfig{sortParam},
		RowLinks:          links,
		ChartingConfig:    cs.BuildCharting(),
	}
}

// resolveTopQueriesSource picks the statistics store that answers this request.
//
// Query Store is preferred: it keeps per-database history that survives restarts and plan
// cache eviction. The plan cache is the fallback for servers that cannot use it - Query
// Store does not exist before SQL Server 2016 (13.x) and may be disabled on newer servers.
func (f *funcTopQueries) resolveTopQueriesSource(ctx context.Context) (statsSource, map[string]bool, error) {
	supported, err := f.router.queryStore.supported(ctx)
	if err != nil {
		return "", nil, err
	}
	if supported {
		cols, err := f.router.queryStore.columns(ctx)
		if err == nil {
			return statsSourceQueryStore, cols, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", nil, err
		}
	}

	cols, err := f.detectPlanCacheColumns(ctx)
	if err != nil {
		return "", nil, err
	}
	return statsSourcePlanCache, cols, nil
}

// detectPlanCacheColumns probes which sys.dm_exec_query_stats columns this release exposes.
// The DMV grew columns over time (rows in 2008 R2 SP1, DOP and memory grants in 2016), and
// probing keeps the query free of version arithmetic.
func (f *funcTopQueries) detectPlanCacheColumns(ctx context.Context) (map[string]bool, error) {
	f.planCacheColsMu.RLock()
	cached := f.planCacheCols
	f.planCacheColsMu.RUnlock()
	if cached != nil {
		return cached, nil
	}

	rows, err := f.router.deps.DB().QueryContext(ctx, queryPlanCacheColumns)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("failed to query plan cache columns: %w", err)
	}
	defer rows.Close()

	columnNames, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("failed to get column names: %w", err)
	}

	cols := make(map[string]bool, len(columnNames))
	for _, colName := range columnNames {
		cols[strings.ToLower(colName)] = true
	}

	// query_hash arrived in SQL Server 2008 and is the grouping key; execution_count is the
	// denominator of every average. Without them the plan cache cannot answer at all.
	if !cols["query_hash"] || !cols["execution_count"] {
		return nil, errTopQueriesNoSource
	}

	f.planCacheColsMu.Lock()
	defer f.planCacheColsMu.Unlock()
	if f.planCacheCols == nil {
		f.planCacheCols = cols
	}
	return f.planCacheCols, nil
}

// statsSourceColumn reports which store produced the rows. It is hidden on the
// Query Store path, where it is the expected source and the value is constant, and shown on
// the plan cache fallback, where cache-resident numbers must not be read as history.
func statsSourceColumn(source statsSource) queryColumn {
	return queryColumn{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "source",
			Tooltip:   "Statistics source (query-store, plan-cache)",
			Type:      funcapi.FieldTypeString,
			Visible:   source == statsSourcePlanCache,
			Transform: funcapi.FieldTransformNone,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
			Filter:    funcapi.FieldFilterMultiselect,
		},
	}
}

func topQueriesHelp(source statsSource) string {
	if source == statsSourcePlanCache {
		return topQueriesHelpPlanCache
	}
	return topQueriesHelpQueryStore
}

func (f *funcTopQueries) buildTopQueriesSQL(source statsSource, cols []queryColumn, sortColumn string, timeWindowDays int, limit int) string {
	if source == statsSourcePlanCache {
		return f.buildPlanCacheSQL(cols, sortColumn, timeWindowDays, limit)
	}
	return f.router.queryStore.buildSQL(cols, sortColumn, timeWindowDays, limit)
}

// buildPlanCacheSelectExpressions mirrors queryStoreSelectExpressions for sys.dm_exec_query_stats.
// The two sources need separate aggregation: Query Store stores per-interval averages that
// must be re-weighted by execution count, while the plan cache stores running totals that
// only need dividing. Averages multiply by 1.0 first because both operands are bigint and
// integer division would truncate fractional values such as DOP.
func (f *funcTopQueries) buildPlanCacheSelectExpressions(cols []queryColumn) []string {
	var selectParts []string

	for _, col := range cols {
		var expr string
		switch {
		case col.IsIdentity:
			switch col.Name {
			case "queryHash":
				// Same hex rendering as the Query Store path, so error attribution keeps matching.
				expr = fmt.Sprintf("CONVERT(VARCHAR(64), qs.query_hash, 1) AS [%s]", col.Name)
			case "query":
				expr = fmt.Sprintf("MIN(qs.query_sql_text) AS [%s]", col.Name)
			case "database":
				expr = fmt.Sprintf("MIN(qs.database_name) AS [%s]", col.Name)
			}
		case col.Name == "calls":
			expr = fmt.Sprintf("SUM(qs.execution_count) AS [%s]", col.Name)
		case col.Name == "totalTime":
			expr = fmt.Sprintf("SUM(qs.total_elapsed_time) / 1000.0 AS [%s]", col.Name)
		case col.NeedsAvg && col.IsMicroseconds:
			expr = fmt.Sprintf("CASE WHEN SUM(qs.execution_count) > 0 THEN SUM(qs.%s) * 1.0 / SUM(qs.execution_count) / 1000.0 ELSE 0 END AS [%s]", col.CacheColumn, col.Name)
		case col.NeedsAvg:
			expr = fmt.Sprintf("CASE WHEN SUM(qs.execution_count) > 0 THEN SUM(qs.%s) * 1.0 / SUM(qs.execution_count) ELSE 0 END AS [%s]", col.CacheColumn, col.Name)
		case strings.HasPrefix(col.CacheColumn, "last_"):
			expr = lastValueExpression(col, "qs", col.CacheColumn)
		default:
			aggFunc := "MAX"
			if strings.HasPrefix(col.CacheColumn, "min_") {
				aggFunc = "MIN"
			}
			if col.IsMicroseconds {
				expr = fmt.Sprintf("%s(qs.%s) / 1000.0 AS [%s]", aggFunc, col.CacheColumn, col.Name)
			} else {
				expr = fmt.Sprintf("%s(qs.%s) AS [%s]", aggFunc, col.CacheColumn, col.Name)
			}
		}
		if expr != "" {
			selectParts = append(selectParts, expr)
		}
	}
	return selectParts
}

// buildPlanCacheSQL aggregates cached plans by query hash across the whole instance.
//
// The statement text lives in the plan cache rather than alongside the statistics, so the
// text function has to be applied before grouping. The recency predicate is pushed into the
// derived table so the optimizer can discard rows before that apply. Unlike Query Store,
// the plan cache has no interval history, so the configured window filters by last
// execution instead of aggregating a period.
func (f *funcTopQueries) buildPlanCacheSQL(cols []queryColumn, sortColumn string, timeWindowDays int, limit int) string {
	selectExpr := strings.Join(f.buildPlanCacheSelectExpressions(cols), ",\n  ")

	recencyFilter := ""
	if timeWindowDays > 0 {
		// last_execution_time is recorded in the server's own time zone, so compare with GETDATE().
		recencyFilter = fmt.Sprintf("AND qs.last_execution_time >= DATEADD(day, -%d, GETDATE())", timeWindowDays)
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
`, limit, selectExpr, recencyFilter, sortColumn)
}

func (r *router) topQueriesPermissionMessage() string {
	if r.deps.ServerInfo().AzureSQLDatabase {
		return "top-queries requires VIEW DATABASE PERFORMANCE STATE for Query Store; plan-cache access requires VIEW DATABASE STATE or administrator/##MS_ServerStateReader## access, depending on the Azure SQL Database service tier"
	}
	if r.deps.ServerInfo().MajorVersion >= 16 {
		return "top-queries requires VIEW SERVER PERFORMANCE STATE for the plan cache, or VIEW DATABASE PERFORMANCE STATE in every queried user database for Query Store"
	}
	return "top-queries requires VIEW SERVER STATE for the plan cache, or VIEW DATABASE STATE in every queried user database for Query Store"
}
