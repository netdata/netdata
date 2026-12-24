// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMSSQLMethods(t *testing.T) {
	methods := Methods()

	ids := make([]string, 0, len(methods))
	for _, method := range methods {
		ids = append(ids, method.ID)
	}
	assert.Equal(t, []string{
		"top-queries",
		"query-history",
		"query-plan",
		"plan-history",
		"running-queries",
		"deadlock-info",
		"error-info",
	}, ids)

	// The sort options must be known before any job runs.
	for _, method := range []funcapi.FunctionConfig{methods[0], methods[1], methods[3]} {
		require.Len(t, method.RequiredParams, 1, method.ID)
		assert.Equal(t, paramSort, method.RequiredParams[0].ID, method.ID)
		assert.NotEmpty(t, method.RequiredParams[0].Options, method.ID)
	}
}

// planCacheProbeColumns is the subset a SQL Server 2014 instance exposes for the columns
// this test suite exercises.
var planCacheProbeColumns = []string{"query_hash", "execution_count", "total_elapsed_time"}

// A server without sys.databases.is_query_store_on (pre-2016) has no Query Store at all, so
// top-queries must answer from the plan cache instead of reporting itself unavailable.
func TestTopQueries_FallsBackToPlanCacheWhenQueryStoreCatalogMissing(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("is_query_store_on").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(`SELECT TOP 0 \* FROM sys\.dm_exec_query_stats`).
		WillReturnRows(sqlmock.NewRows(planCacheProbeColumns))

	router := newTestRouter(db)
	router.deps.(*testDeps).info = ServerInfo{
		MajorVersion:     12,
		AzureSQLDatabase: false,
	}
	handler := newFuncTopQueries(router)

	params, err := handler.MethodParams(context.Background(), topQueriesMethodID)
	require.NoError(t, err)
	require.Len(t, params, 1)
	assert.NotEmpty(t, params[0].Options)

	require.NoError(t, mock.ExpectationsWereMet())
}

// Query Store present but not turned on anywhere is the common 2016+ default. It must fall
// back to the plan cache rather than report the function unavailable.
func TestTopQueries_FallsBackToPlanCacheWhenQueryStoreNotEnabledOnAnyDatabase(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("is_query_store_on").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery("SELECT TOP 1 name").WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`SELECT TOP 0 \* FROM sys\.dm_exec_query_stats`).
		WillReturnRows(sqlmock.NewRows(planCacheProbeColumns))

	router := newTestRouter(db)
	router.deps.(*testDeps).info = ServerInfo{
		MajorVersion:     16,
		AzureSQLDatabase: false,
	}
	handler := newFuncTopQueries(router)

	source, cols, err := handler.resolveTopQueriesSource(context.Background())
	require.NoError(t, err)
	assert.Equal(t, statsSourcePlanCache, source)
	assert.True(t, cols["execution_count"])
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestTopQueries_FallsBackToPlanCacheWhenQueryStoreDetectionFails(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("is_query_store_on").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery("SELECT TOP 1 name").WillReturnError(errors.New("Query Store catalog unavailable"))
	mock.ExpectQuery(`SELECT TOP 0 \* FROM sys\.dm_exec_query_stats`).
		WillReturnRows(sqlmock.NewRows(planCacheProbeColumns))

	router := newTestRouter(db)
	router.deps.(*testDeps).info = ServerInfo{
		MajorVersion:     16,
		AzureSQLDatabase: false,
	}
	handler := newFuncTopQueries(router)

	source, cols, err := handler.resolveTopQueriesSource(context.Background())
	require.NoError(t, err)
	assert.Equal(t, statsSourcePlanCache, source)
	assert.True(t, cols["execution_count"])
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestTopQueries_SourceFollowsQueryStoreEnablement(t *testing.T) {
	for name, edition := range map[string]int{"server": 3, "azure database": engineEditionAzureSQLDatabase} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()

			availabilityQuery := "SELECT TOP 1 name"
			if edition == engineEditionAzureSQLDatabase {
				availabilityQuery = "FROM sys.database_query_store_options"
			} else {
				mock.ExpectQuery("is_query_store_on").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
			}
			mock.ExpectQuery(availabilityQuery).WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("appdb"))
			mock.ExpectQuery(`SELECT TOP 0 .*query_store_runtime_stats`).
				WillReturnRows(sqlmock.NewRows([]string{"count_executions", "avg_duration"}))
			mock.ExpectQuery(availabilityQuery).WillReturnError(sql.ErrNoRows)
			mock.ExpectQuery(`SELECT TOP 0 \* FROM sys.dm_exec_query_stats`).
				WillReturnRows(sqlmock.NewRows(planCacheProbeColumns))
			mock.ExpectQuery(availabilityQuery).WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("appdb"))

			router := newTestRouter(db)
			router.deps.(*testDeps).info = ServerInfo{
				MajorVersion:     16,
				AzureSQLDatabase: edition == engineEditionAzureSQLDatabase,
			}
			handler := newFuncTopQueries(router)
			for _, want := range []statsSource{statsSourceQueryStore, statsSourcePlanCache, statsSourceQueryStore} {
				source, _, err := handler.resolveTopQueriesSource(context.Background())
				require.NoError(t, err)
				assert.Equal(t, want, source)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// A plan cache without query_hash (before SQL Server 2008) cannot be grouped by query, and
// with no Query Store either there is nothing left to answer with.
func TestTopQueries_UnavailableWhenNeitherSourceIsUsable(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("is_query_store_on").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(`SELECT TOP 0 \* FROM sys\.dm_exec_query_stats`).
		WillReturnRows(sqlmock.NewRows([]string{"execution_count"}))

	router := newTestRouter(db)
	router.deps.(*testDeps).info = ServerInfo{
		MajorVersion:     10,
		AzureSQLDatabase: false,
	}
	handler := newFuncTopQueries(router)

	response := handler.collectData(context.Background(), "")
	assert.Equal(t, 503, response.Status)
	assert.Contains(t, response.Message, "no usable query statistics source")
	require.NoError(t, mock.ExpectationsWereMet())
}

// The response identifies its source and preserves empty attribution from an available target.
func TestTopQueries_PlanCacheResponseReportsItsSource(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("is_query_store_on").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(`SELECT TOP 0 \* FROM sys\.dm_exec_query_stats`).
		WillReturnRows(sqlmock.NewRows(planCacheProbeColumns))
	mock.ExpectQuery(`CROSS APPLY sys\.dm_exec_sql_text`).
		WillReturnRows(sqlmock.NewRows([]string{"queryHash", "query", "totalTime", "calls", "database", "avgTime"}).
			AddRow("0x1122334455667788", "SELECT 1", 42.0, 7, "appdb", 6.0))
	mock.ExpectQuery("server_event_session_fields").WithArgs("netdata_errors").
		WillReturnRows(sqlmock.NewRows([]string{"file_path"}).AddRow("netdata_errors.xel"))
	mock.ExpectQuery("fn_xe_file_target_read_file").WithArgs("netdata_errors_0_*.xel", "netdata_errors_0_", "error_reported", 500).
		WillReturnRows(sqlmock.NewRows([]string{"event_time", "error_number", "error_state", "message", "sql_text", "query_hash"}))

	router := newTestRouter(db)
	router.deps.(*testDeps).info = ServerInfo{
		MajorVersion:     12,
		AzureSQLDatabase: false,
	}
	handler := newFuncTopQueries(router)

	response := handler.collectData(context.Background(), "")
	require.Equal(t, 200, response.Status)
	assert.Contains(t, response.Help, "plan cache")
	sourceCol, ok := response.Columns["source"].(map[string]any)
	require.True(t, ok, "expected a source column")
	assert.Equal(t, true, sourceCol["visible"], "source must be visible on the fallback")

	sourceIdx, ok := sourceCol["index"].(int)
	require.True(t, ok)
	rows, ok := response.Data.([][]any)
	require.True(t, ok)
	require.Len(t, rows, 1)
	assert.Equal(t, string(statsSourcePlanCache), rows[0][sourceIdx])
	attrCol := response.Columns["errorAttribution"].(map[string]any)
	assert.Equal(t, mssqlErrorAttrNoData, rows[0][attrCol["index"].(int)])

	assert.Empty(t, response.RowLinks, "Query Plan reads Query Store only")
	assert.NotContains(t, response.Columns, statementIDColumn)

	// Plan attribution reads Query Store plan XML, so its columns stay empty here.
	for _, id := range []string{"hashMatch", "mergeJoin", "nestedLoops", "sorts"} {
		col, ok := response.Columns[id].(map[string]any)
		require.True(t, ok, "expected column %s", id)
		idx, ok := col["index"].(int)
		require.True(t, ok)
		assert.Nil(t, rows[0][idx], "%s must be empty on the plan cache source", id)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestTopQueries_QueryStoreRowsOpenTheirPlans(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("is_query_store_on").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery("SELECT TOP 1 name").WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("shop"))
	mock.ExpectQuery(`SELECT TOP 0 .*query_store_runtime_stats`).
		WillReturnRows(sqlmock.NewRows([]string{"count_executions", "avg_duration"}))
	mock.ExpectQuery(`MIN\(rs.query_id\) AS \[statementId\]`).
		WillReturnRows(sqlmock.NewRows([]string{"queryHash", "query", "totalTime", "calls", "database", "avgTime", "statementId"}).
			AddRow("0x1122334455667788", "SELECT 1", 42.0, 7, "shop", 6.0, 70))
	// The reads of errors and plan operators fail here, and the rows are still complete.

	response := newFuncTopQueries(newTestRouter(db)).collectData(t.Context(), "")

	require.Equal(t, 200, response.Status, response.Message)
	index := response.Columns[statementIDColumn].(map[string]any)["index"].(int)
	assert.Equal(t, statementID("shop", 70), response.Data.([][]any)[0][index])
	assert.NoError(t, funcapi.ValidateRowLinks(response.RowLinks, response.Columns, response.RequiredParams))
	assert.Len(t, response.RowLinks, 1)
}

func TestBuildPlanCacheSQL(t *testing.T) {
	f := &funcTopQueries{}
	cols := availableQueryColumns(queryColumns, statsSourcePlanCache, map[string]bool{
		"query_hash": true, "execution_count": true, "total_elapsed_time": true, "total_dop": true,
	})

	t.Run("aggregates the plan cache by query hash", func(t *testing.T) {
		query := f.buildPlanCacheSQL(cols, "calls", 7, 500)

		assert.Contains(t, query, "FROM sys.dm_exec_query_stats AS qs")
		assert.Contains(t, query, "CROSS APPLY sys.dm_exec_sql_text(qs.sql_handle)")
		assert.Contains(t, query, "GROUP BY qs.query_hash")
		assert.Contains(t, query, "SELECT TOP 500")
		assert.Contains(t, query, "ORDER BY [calls] DESC")
		assert.Contains(t, query, "NOT IN ('master', 'tempdb', 'model', 'msdb')")
		// Same hex rendering as Query Store, so error attribution still matches.
		assert.Contains(t, query, "CONVERT(VARCHAR(64), qs.query_hash, 1) AS [queryHash]")
		// Averages must not truncate: both operands are bigint.
		assert.Contains(t, query, "SUM(qs.total_dop) * 1.0 / SUM(qs.execution_count)")
		assert.NotContains(t, query, "query_store")
	})

	t.Run("filters by last execution when a window is configured", func(t *testing.T) {
		query := f.buildPlanCacheSQL(cols, "calls", 3, 10)
		assert.Contains(t, query, "qs.last_execution_time >= DATEADD(day, -3, GETDATE())")
	})

	t.Run("omits the recency filter when the window is disabled", func(t *testing.T) {
		query := f.buildPlanCacheSQL(cols, "calls", 0, 10)
		assert.NotContains(t, query, "DATEADD")
	})
}

func TestTopQueriesSourceColumn_VisibleOnlyOnTheFallback(t *testing.T) {
	assert.False(t, statsSourceColumn(statsSourceQueryStore).Visible)
	assert.True(t, statsSourceColumn(statsSourcePlanCache).Visible)
	assert.Equal(t, topQueriesHelpQueryStore, topQueriesHelp(statsSourceQueryStore))
	assert.Equal(t, topQueriesHelpPlanCache, topQueriesHelp(statsSourcePlanCache))
}

func TestTopQueries_QueryStoreCapabilityTimeout(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("is_query_store_on").WillReturnError(context.DeadlineExceeded)
	mock.ExpectQuery("is_query_store_on").WillReturnError(context.DeadlineExceeded)

	router := newTestRouter(db)
	router.deps.(*testDeps).info = ServerInfo{
		MajorVersion:     16,
		AzureSQLDatabase: false,
	}
	handler := newFuncTopQueries(router)

	method := topQueriesFunctionConfig()
	params, err := handler.MethodParams(context.Background(), topQueriesMethodID)
	require.NoError(t, err)
	params = funcapi.MergeParamConfigs(method.RequiredParams, params)
	resolved := funcapi.ResolveParams(params, nil)

	response := handler.Handle(context.Background(), topQueriesMethodID, resolved)
	assert.Equal(t, 504, response.Status)
	assert.Contains(t, response.Message, "timed out")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestTopQueries_QueryStoreCapabilityError(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	probeErr := errors.New("capability probe failed")
	mock.ExpectQuery("is_query_store_on").WillReturnError(probeErr)
	mock.ExpectQuery("is_query_store_on").WillReturnError(probeErr)

	router := newTestRouter(db)
	router.deps.(*testDeps).info = ServerInfo{
		MajorVersion:     16,
		AzureSQLDatabase: false,
	}
	handler := newFuncTopQueries(router)

	method := topQueriesFunctionConfig()
	params, err := handler.MethodParams(context.Background(), topQueriesMethodID)
	require.NoError(t, err)
	params = funcapi.MergeParamConfigs(method.RequiredParams, params)
	resolved := funcapi.ResolveParams(params, nil)

	response := handler.Handle(context.Background(), topQueriesMethodID, resolved)
	assert.Equal(t, 500, response.Status)
	assert.Contains(t, response.Message, probeErr.Error())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestTopQueries_QueryStoreColumnDiscoveryTimeout(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("SELECT TOP 1 name").WillReturnError(context.DeadlineExceeded)

	supported := true
	router := newTestRouter(db)
	router.queryStore.cachedSupported = &supported
	router.deps.(*testDeps).info = ServerInfo{
		MajorVersion:     16,
		AzureSQLDatabase: false,
	}
	handler := newFuncTopQueries(router)

	response := handler.collectData(context.Background(), "")
	assert.Equal(t, 504, response.Status)
	assert.Contains(t, response.Message, "timed out")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestTopQueries_QueryStoreColumnDiscoveryCancellation(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("SELECT TOP 1 name").WillReturnError(context.Canceled)

	supported := true
	router := newTestRouter(db)
	router.queryStore.cachedSupported = &supported
	handler := newFuncTopQueries(router)

	response := handler.collectData(context.Background(), "")
	assert.Equal(t, 499, response.Status)
	assert.Contains(t, response.Message, "canceled")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestTopQueries_QueryStorePermissionDenied(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("is_query_store_on").
		WillReturnError(errors.New("VIEW SERVER PERFORMANCE STATE permission was denied"))

	router := newTestRouter(db)
	router.deps.(*testDeps).info = ServerInfo{
		MajorVersion:     16,
		AzureSQLDatabase: false,
	}
	handler := newFuncTopQueries(router)

	response := handler.collectData(context.Background(), "")
	assert.Equal(t, 403, response.Status)
	assert.Contains(t, response.Message, "VIEW SERVER PERFORMANCE STATE")
	assert.Contains(t, response.Message, "VIEW DATABASE PERFORMANCE STATE")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestTopQueries_MethodParamsDefersTransientColumnDiscoveryErrorsToHandle(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("SELECT TOP 1 name").WillReturnError(context.DeadlineExceeded)

	supported := true
	router := newTestRouter(db)
	router.queryStore.cachedSupported = &supported
	router.deps.(*testDeps).info = ServerInfo{
		MajorVersion:     16,
		AzureSQLDatabase: false,
	}
	handler := newFuncTopQueries(router)

	params, err := handler.MethodParams(context.Background(), topQueriesMethodID)
	require.NoError(t, err)
	assert.Nil(t, params)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestFetchMSSQLPlanOpsForDB_AzureSQLDatabaseUsesCurrentDatabase(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery(`FROM sys\.query_store_query q`).
		WillReturnRows(sqlmock.NewRows([]string{"query_hash", "query_plan"}))

	router := newTestRouter(db)
	router.deps.(*testDeps).info = ServerInfo{
		MajorVersion:     12,
		AzureSQLDatabase: true,
	}

	ops, err := router.fetchMSSQLPlanOpsForDB(context.Background(), "azure-db", []string{"0x01"})
	require.NoError(t, err)
	assert.Empty(t, ops)
	require.NoError(t, mock.ExpectationsWereMet())
}
