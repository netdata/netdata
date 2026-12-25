// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mssqlDriver "github.com/microsoft/go-mssqldb"
	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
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
		require.NotEmpty(t, method.RequiredParams, method.ID)
		assert.Equal(t, paramSort, method.RequiredParams[0].ID, method.ID)
		assert.NotEmpty(t, method.RequiredParams[0].Options, method.ID)
	}
}

// One database that cannot be read must not hide the queries of the others.
func TestTopQueries_RanksDatabasesTogetherAndNamesTheMissing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()

		expectTopQueriesHistory(mock,
			databaseRow{
				name:   "closed",
				closed: true,
			},
			databaseRow{
				name: "old",
				off:  true,
			},
			databaseRow{
				name: "sales",
			},
			databaseRow{
				name: "shop",
			},
		)
		columns := []string{
			"queryHash", "query", "totalTime", "totalLockWait", "calls", "database", "avgTime",
			"lastPlan", "lastQuery", "capturesWaits",
		}
		week := []any{
			sql.Named("after", time.Now().UTC().Add(-7*24*time.Hour)),
			sql.Named("before", time.Now().UTC()),
			sql.Named("startedBefore", time.Now().UTC().Add(-time.Minute)),
		}
		expectQueryStoreActivity(mock, "sales", true).WithArgs(week[0])
		mock.ExpectQuery(`SELECT TOP 2 .+ FROM \[sales\].+ ORDER BY CASE @sort .+ WHEN 3 THEN CAST\(ranked\.\[totalLockWait\] AS FLOAT\) .+ DESC`).
			WithArgs(sql.Named("sort", 3), week[0], week[1], week[2]).
			WillReturnRows(sqlmock.NewRows(columns).
				AddRow("0x01", "second", 9.5, 8, 3, "sales", 3.1, 7, 70, 1).
				AddRow("0x02", "fourth", 9.5, nil, 3, "sales", 3.1, 8, 80, 1))
		expectQueryStoreActivity(mock, "shop", true).WithArgs(week[0])
		mock.ExpectQuery(`SELECT TOP 2 .+ FROM \[shop\].+ ORDER BY CASE @sort .+ WHEN 3 THEN CAST\(ranked\.\[totalLockWait\] AS FLOAT\) .+ DESC`).
			WithArgs(sql.Named("sort", 3), week[0], week[1], week[2]).
			WillReturnRows(sqlmock.NewRows(columns).
				AddRow("0x01", "first", 10.5, 9, 4, "shop", 2.6, 7, 70, 1).
				AddRow("0x03", "third", 1, 0, 1, "shop", 1, 8, 80, 1))

		response := callTopQueries(t.Context(), db, ServerInfo{}, FunctionsConfig{
			TopQueries: TopQueriesConfig{
				Limit: 2,
			},
		}, "totalLockWait")

		require.Equal(t, 200, response.Status, response.Message)
		normal := map[string]any{"severity": "normal"}
		assert.Equal(t, [][]any{
			{
				nil, missingDatabaseAccess("monitoring", "Top Queries").of("closed"), nil, nil, nil, nil, nil,
				map[string]any{"severity": "warning"}, "warning:0", noStatementID, nil,
			},
			{"0x01", "first", 10.5, 9.0, int64(4), "shop", 2.6, normal, "query:shop:7", statementID("shop", 70), "7"},
			{
				"0x01",
				"second",
				9.5,
				8.0,
				int64(3),
				"sales",
				3.1,
				normal,
				"query:sales:7",
				statementID("sales", 70),
				"7",
			},
		}, response.Data)
		assertQueryRowKeys(t, response)
		assert.Equal(t, "Lock Wait", response.DefaultSortColumn)
		assert.True(t, strings.HasSuffix(response.Help, "\n\nNo data from databases where Query Store is off: old."), response.Help)
		assert.NoError(t, funcapi.ValidateRowLinks(response.RowLinks, response.Columns, response.RequiredParams))
		assert.Len(t, response.RowLinks, 1)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestTopQueries_NamesItsPeriod(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg       FunctionsConfig
		wantAfter time.Duration // before now, zero for the whole history
		wantSort  string
		wantHelp  string
	}{
		"default": {
			wantAfter: 7 * 24 * time.Hour,
			wantSort:  "Total Time, last 7 days",
			wantHelp: "The queries that cost the most in the last 7 days, from Query Store. " +
				"The time picker does not change this period. Use Query History for another period. " + queryTextWarning,
		},
		// In zones with summer time this crosses a UTC offset change from synctest's January start.
		"180 elapsed days": {
			cfg:       FunctionsConfig{TopQueries: TopQueriesConfig{TimeWindowDays: 180}},
			wantAfter: 180 * 24 * time.Hour,
			wantSort:  "Total Time, last 180 days",
			wantHelp: "The queries that cost the most in the last 180 days, from Query Store. " +
				"The time picker does not change this period. Use Query History for another period. " + queryTextWarning,
		},
		"one day, without Query History": {
			cfg: FunctionsConfig{
				TopQueries: TopQueriesConfig{
					TimeWindowDays: 1,
				},
				QueryHistory: QueryHistoryConfig{
					Disabled: true,
				},
			},
			wantAfter: 24 * time.Hour,
			wantSort:  "Total Time, last day",
			wantHelp: "The queries that cost the most in the last day, from Query Store. " +
				"The time picker does not change this period. " + queryTextWarning,
		},
		"everything": {
			cfg: FunctionsConfig{
				TopQueries: TopQueriesConfig{
					TimeWindowDays: -1,
				},
			},
			wantSort: "Total Time, all history",
			wantHelp: "The queries that cost the most in all history, from Query Store. " +
				"The time picker does not change this period. Use Query History for another period. " + queryTextWarning,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				require.NoError(t, err)
				defer db.Close()

				after := time.Unix(0, 0).UTC()
				if tc.wantAfter > 0 {
					after = time.Now().UTC().Add(-tc.wantAfter)
				}
				expectTopQueriesHistory(mock, databaseRow{
					name: "shop",
				})
				expectQueryStoreActivity(mock, "shop", true).WithArgs(sql.Named("after", after))
				mock.ExpectQuery("SELECT TOP 500").
					WithArgs(sqlmock.AnyArg(), sql.Named("after", after), sql.Named("before", time.Now().UTC()), sqlmock.AnyArg()).
					WillReturnRows(sqlmock.NewRows([]string{"calls"}))

				response := callTopQueries(t.Context(), db, ServerInfo{}, tc.cfg, "")

				require.Equal(t, 200, response.Status, response.Message)
				assert.Equal(t, tc.wantHelp, response.Help)
				require.Len(t, response.RequiredParams, 1)
				option := response.RequiredParams[0].Options[0]
				assert.Equal(t, "totalTime", option.ID)
				assert.Equal(t, tc.wantSort, option.Name)
				require.NoError(t, mock.ExpectationsWereMet())
			})
		})
	}
}

func TestTopQueries_PlanCacheAnswersWithoutQueryStore(t *testing.T) {
	for name, tc := range map[string]struct {
		server      ServerInfo
		prepare     func(sqlmock.Sqlmock)
		wantNotices []string
	}{
		"server without Query Store": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
			},
			wantNotices: []string{
				"This server has no Query Store. " +
					"These numbers come from the plan cache and are lost when SQL Server restarts.",
			},
		},
		"Query Store off in every database": {
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryStoreDatabases(m, nil, []string{"shop"})
			},
			wantNotices: []string{
				"Query Store is off. These numbers come from the plan cache and are lost when SQL Server restarts.",
			},
		},
		"Query Store off in Azure SQL Database": {
			server: ServerInfo{
				MajorVersion:     12,
				AzureSQLDatabase: true,
			},
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("FROM sys.database_query_store_options").WillReturnRows(sqlmock.NewRows([]string{"name"}))
			},
			wantNotices: []string{
				"Query Store is off. These numbers come from the plan cache and are lost when SQL Server restarts.",
			},
		},
		"no database that can be read": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
				m.ExpectQuery("HAS_DBACCESS").WillReturnRows(databaseRows(
					databaseRow{
						name:    "archive",
						offline: true,
					},
					databaseRow{
						name:   "shop",
						closed: true,
					},
				))
			},
			wantNotices: []string{
				"Netdata cannot read Query Store. " +
					"These numbers come from the plan cache and are lost when SQL Server restarts.",
				missingNotOnline.of("archive"),
				missingDatabaseAccess("monitoring", "Top Queries").of("shop"),
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			tc.prepare(mock)
			// The columns of SQL Server 2008.
			mock.ExpectQuery(`SELECT TOP 0 \* FROM sys\.dm_exec_query_stats`).WillReturnRows(sqlmock.NewRows([]string{
				"query_hash", "execution_count", "total_elapsed_time", "total_worker_time", "total_logical_reads",
			}))
			mock.ExpectQuery(`SELECT TOP 500 .+ CROSS APPLY sys\.dm_exec_sql_text.+ ORDER BY \[totalTime\] DESC`).
				WillReturnRows(sqlmock.NewRows([]string{
					"queryHash", "query", "totalTime", "totalCpu", "totalReads", "calls", "database",
					"avgTime", "avgCpu", "avgReads",
				}).
					AddRow("0x01", "SELECT 1", 42, 7, 14, 7, nil, 6, 1, 2))

			response := callTopQueries(t.Context(), db, tc.server, FunctionsConfig{}, "")

			require.Equal(t, 200, response.Status, response.Message)
			assert.Contains(t, response.Help, "last 7 days")
			assert.Contains(t, response.Help, "since each plan was cached")
			assertQueryRowKeys(t, response)
			rows := response.Data.([][]any)
			require.Len(t, rows, len(tc.wantNotices)+1)
			for i, want := range tc.wantNotices {
				assert.Equal(t, want, rows[i][1])
			}
			assert.Equal(t, []any{
				"0x01", "SELECT 1", 42.0, 7.0, int64(14), int64(7), nil, 6.0, 1.0, 2.0,
				map[string]any{"severity": "normal"}, "query:0x01", noStatementID, nil,
			}, rows[len(rows)-1])
			assert.NotContains(t, response.Columns, "Lock Wait", "the plan cache does not know waits")
			assert.Empty(t, response.RowLinks, "Query Plan reads Query Store only")
			assert.Equal(t, "Total Time, ran in the last 7 days", response.RequiredParams[0].Options[0].Name)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestTopQueries_CacheFilter(t *testing.T) {
	for name, tc := range map[string]struct {
		days  int
		label string
	}{
		"one day":   {days: 1, label: "ran in the last day"},
		"custom":    {days: 3, label: "ran in the last 3 days"},
		"unlimited": {days: -1, label: "all cached plans"},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			mock.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
			mock.ExpectQuery("SELECT TOP 0").WillReturnRows(sqlmock.NewRows([]string{"query_hash", "execution_count", "total_elapsed_time"}))
			router := newRouter(&testDeps{db: db}, logger.New(), FunctionsConfig{TopQueries: TopQueriesConfig{TimeWindowDays: tc.days}})
			info := router.HandleRaw(t.Context(), funcapi.RawMethodRequest{Method: topQueriesMethodID, Info: true})
			require.Equal(t, 200, info.Status, info.Message)
			assert.Contains(t, info.Help, tc.label)
			for _, choice := range info.RequiredParams[0].Options {
				assert.Contains(t, choice.Name, tc.label)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// A saved sort can disappear before a refresh. Exercise the declared dispatch path:
// structured methods would reject this selection before Handle runs.
func TestTopQueries_SavedSort(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	require.True(t, topQueriesFunctionConfig().RawRequest)
	require.True(t, topQueriesFunctionConfig().ManagedInfo)
	router := newTestRouter(db)
	expectTopQueriesHistory(mock, databaseRow{name: "shop"})
	info := router.HandleRaw(t.Context(), funcapi.RawMethodRequest{Method: topQueriesMethodID, Info: true})
	require.Equal(t, 200, info.Status)
	require.Equal(t, queryColumnLockWait, info.RequiredParams[0].Options[1].ID)
	mock.ExpectQuery("HAS_DBACCESS").WillReturnRows(databaseRows(databaseRow{name: "shop", off: true}))
	mock.ExpectQuery("SELECT TOP 0").WillReturnRows(sqlmock.NewRows([]string{"query_hash", "execution_count", "total_elapsed_time"}))
	mock.ExpectQuery(`dm_exec_sql_text.+ORDER BY \[totalTime\] DESC`).WillReturnRows(sqlmock.NewRows([]string{"queryHash"}))
	response := router.HandleRaw(t.Context(), funcapi.RawMethodRequest{
		Method: topQueriesMethodID, Payload: []byte(`{"selections":{"__sort":["totalLockWait"]}}`),
	})
	require.Equal(t, 200, response.Status, response.Message)
	assert.Equal(t, "Total Time", response.DefaultSortColumn)
	assert.NotContains(t, response.Columns, "Lock Wait")
	assert.Contains(t, planHistoryRows(t, response)[0]["Query"], "plan cache")
	for _, arg := range []string{"__sort:notASort", "__sort:query"} {
		invalid := router.HandleRaw(t.Context(), funcapi.RawMethodRequest{Method: topQueriesMethodID, Args: []string{arg}})
		assert.Equal(t, 400, invalid.Status)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestTopQueries_OneDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()
		mock.ExpectQuery("SELECT COUNT").WillDelayFor(700 * time.Millisecond).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		mock.ExpectQuery("SELECT TOP 0").WillDelayFor(700 * time.Millisecond).WillReturnRows(sqlmock.NewRows([]string{"query_hash", "execution_count"}))
		router := newRouter(&testDeps{db: db}, logger.New(), FunctionsConfig{TopQueries: TopQueriesConfig{Timeout: confopt.Duration(time.Second)}})
		start := time.Now()
		response := router.HandleRaw(t.Context(), funcapi.RawMethodRequest{Method: topQueriesMethodID})
		assert.Equal(t, 504, response.Status)
		assert.Equal(t, time.Second, time.Since(start))
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestTopQueries_SourceFollowsQueryStore(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	f := newFuncTopQueries(newTestRouter(db))

	expectTopQueriesHistory(mock, databaseRow{
		name: "shop",
	})
	mock.ExpectQuery("HAS_DBACCESS").WillReturnRows(databaseRows(databaseRow{
		name: "shop",
		off:  true,
	}))
	mock.ExpectQuery("SELECT TOP 0").WillReturnRows(sqlmock.NewRows([]string{"query_hash", "execution_count"}))
	mock.ExpectQuery("HAS_DBACCESS").WillReturnRows(databaseRows(databaseRow{
		name: "shop",
	}))

	for _, fromHistory := range []bool{true, false, true} {
		source, err := f.openSource(t.Context())
		require.NoError(t, err)
		assert.Equal(t, fromHistory, source.history != nil)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

// With the columns known from an earlier request, only the read of the statistics meets the refusal.
func TestTopQueries_PlanCacheAnswersWhenTheReadFindsNoDatabase(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	f := newFuncTopQueries(newTestRouter(db))
	shop := databaseRow{
		name: "shop",
	}

	expectTopQueriesHistory(mock, shop)
	expectQueryStoreActivity(mock, "shop", false)
	mock.ExpectQuery("HAS_DBACCESS").WillReturnRows(databaseRows(shop))
	expectQueryStoreActivity(mock, "shop", true).WillReturnError(errReplica)
	mock.ExpectQuery("SELECT TOP 0").
		WillReturnRows(sqlmock.NewRows([]string{"query_hash", "execution_count", "total_elapsed_time"}))
	// The plan cache has no lock waits, so it sorts by its default.
	mock.ExpectQuery(`dm_exec_sql_text.+ ORDER BY \[totalTime\] DESC`).
		WillReturnRows(sqlmock.NewRows([]string{"queryHash", "query", "totalTime", "calls", "database", "avgTime"}).
			AddRow("0x01", "SELECT 1", 42, 7, nil, 6))

	req := funcapi.RawMethodRequest{Method: topQueriesMethodID, Args: []string{"__sort:" + queryColumnLockWait}}
	response := f.HandleRaw(t.Context(), req)
	require.Equal(t, 200, response.Status, response.Message)
	assert.Empty(t, response.Data)
	response = f.HandleRaw(t.Context(), req)
	require.Equal(t, 200, response.Status, response.Message)
	var texts []any
	for _, row := range planHistoryRows(t, response) {
		texts = append(texts, row["Query"])
	}
	assert.Equal(t, []any{
		"Netdata cannot read Query Store. These numbers come from the plan cache and are lost when SQL Server restarts.",
		missingReplica.of("shop"),
		"SELECT 1",
	}, texts)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestTopQueries_Errors(t *testing.T) {
	queryStoreOff := func(m sqlmock.Sqlmock) {
		expectQueryStoreDatabases(m, nil, []string{"shop"})
	}
	noPlanCachePermission := mssqlDriver.Error{
		Number:  300,
		Message: "VIEW SERVER STATE permission was denied on object 'server', database 'master'.",
	}
	for name, tc := range map[string]struct {
		cfg         TopQueriesConfig
		prepare     func(sqlmock.Sqlmock)
		wantStatus  int
		wantMessage string
	}{
		"turned off": {
			cfg: TopQueriesConfig{
				Disabled: true,
			},
			wantStatus:  503,
			wantMessage: "top-queries function has been disabled in configuration",
		},
		"neither Query Store nor hashes in the plan cache": {
			prepare: func(m sqlmock.Sqlmock) {
				queryStoreOff(m)
				m.ExpectQuery("SELECT TOP 0").WillReturnRows(sqlmock.NewRows([]string{"execution_count"}))
			},
			wantStatus:  503,
			wantMessage: "no usable query statistics source",
		},
		"no permission for the plan cache": {
			prepare: func(m sqlmock.Sqlmock) {
				queryStoreOff(m)
				m.ExpectQuery("SELECT TOP 0").WillReturnError(noPlanCachePermission)
				m.ExpectQuery("HAS_PERMS_BY_NAME").
					WillReturnRows(sqlmock.NewRows([]string{"login", "granted"}).AddRow("monitoring", false))
			},
			wantStatus:  403,
			wantMessage: missingServerPermission("monitoring", "VIEW SERVER STATE"),
		},
		"plan cache fails": {
			prepare: func(m sqlmock.Sqlmock) {
				queryStoreOff(m)
				m.ExpectQuery("SELECT TOP 0").WillReturnRows(sqlmock.NewRows([]string{"query_hash", "execution_count"}))
				m.ExpectQuery("SELECT TOP 500").WillReturnError(errors.New("connection reset"))
			},
			wantStatus:  500,
			wantMessage: "failed to read the plan cache: connection reset",
		},
		"Query Store fails": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("SELECT COUNT").WillReturnError(errors.New("connection reset"))
			},
			wantStatus:  500,
			wantMessage: "failed to read Query Store: connection reset",
		},
		"databases time out": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
				m.ExpectQuery("HAS_DBACCESS").WillReturnError(context.DeadlineExceeded)
			},
			wantStatus:  504,
			wantMessage: "functions.top_queries.timeout",
		},
		"plan cache times out": {
			prepare: func(m sqlmock.Sqlmock) {
				queryStoreOff(m)
				m.ExpectQuery("SELECT TOP 0").WillReturnError(context.DeadlineExceeded)
			},
			wantStatus:  504,
			wantMessage: "functions.top_queries.timeout",
		},
		"canceled": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("SELECT COUNT").WillReturnError(context.Canceled)
			},
			wantStatus:  499,
			wantMessage: "canceled",
		},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			if tc.prepare != nil {
				tc.prepare(mock)
			}

			response := callTopQueries(t.Context(), db, ServerInfo{}, FunctionsConfig{
				TopQueries: tc.cfg,
			}, "")

			assert.Equal(t, tc.wantStatus, response.Status)
			assert.Contains(t, response.Message, tc.wantMessage)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestTopQueries_Info(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare    func(sqlmock.Sqlmock)
		want       []string
		wantStatus int
	}{
		"choices of the server": {
			prepare: func(m sqlmock.Sqlmock) {
				expectTopQueriesHistory(m, databaseRow{
					name: "shop",
				})
			},
			want: []string{"totalTime", "totalLockWait", "calls", "avgTime"}, wantStatus: 200,
		},
		"discovery timeout": {wantStatus: 504,
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("SELECT COUNT").WillReturnError(context.DeadlineExceeded)
			},
		},
		"nothing can answer": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
				m.ExpectQuery("SELECT TOP 0").WillReturnRows(sqlmock.NewRows([]string{"execution_count"}))
			},
			wantStatus: 503,
		},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			tc.prepare(mock)

			response := newTestRouter(db).HandleRaw(t.Context(), funcapi.RawMethodRequest{Method: topQueriesMethodID, Info: true})
			require.Equal(t, tc.wantStatus, response.Status, response.Message)
			var got []string
			for _, param := range response.RequiredParams {
				for _, option := range param.Options {
					got = append(got, option.ID)
				}
			}
			assert.Equal(t, tc.want, got)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestPlanCacheSQL(t *testing.T) {
	cols := []queryColumn{
		queryColumns[queryColumnIndex(queryColumns, "calls")],
		queryColumns[queryColumnIndex(queryColumns, "avgDop")],
	}

	query := planCacheSQL(cols, "calls", 3, 10)
	assert.Contains(t, query, "qs.last_execution_time >= DATEADD(day, -3, GETDATE())")
	assert.Contains(t, query, "SUM(qs.total_dop) * 1.0 / SUM(qs.execution_count)", "integers would be cut")

	assert.NotContains(t, planCacheSQL(cols, "calls", 0, 10), "DATEADD")
}

// expectTopQueriesHistory expects the reads before the statistics, on a server with few columns and with waits.
func expectTopQueriesHistory(mock sqlmock.Sqlmock, databases ...databaseRow) {
	mock.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery("HAS_DBACCESS").WillReturnRows(databaseRows(databases...))
	expectQueryHistoryColumns(mock, "count_executions", "avg_duration")
}

// callTopQueries sends the request through the router, as the framework does.
func callTopQueries(
	ctx context.Context,
	db Queryer,
	server ServerInfo,
	cfg FunctionsConfig,
	sort string,
) *funcapi.FunctionResponse {
	handler := NewRouter(&testDeps{
		db:   db,
		info: server,
	}, logger.New(), cfg)
	req := funcapi.RawMethodRequest{Method: topQueriesMethodID}
	if sort != "" {
		req.Args = []string{"__sort:" + sort}
	}
	return handler.(funcapi.RawMethodHandler).HandleRaw(ctx, req)
}
