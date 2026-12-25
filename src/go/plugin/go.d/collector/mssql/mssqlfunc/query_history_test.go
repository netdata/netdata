// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mssqlDriver "github.com/microsoft/go-mssqldb"
	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseQueryHistoryQuery(t *testing.T) {
	now := time.Unix(1_750_000_000, 0)
	at := func(seconds int64) time.Time { return now.Add(time.Duration(seconds) * time.Second) }

	tests := map[string]struct {
		args    []string
		payload string
		want    queryHistoryQuery
		wantErr string
	}{
		"no timeframe reads the last hour": {
			want: queryHistoryQuery{
				after:  at(-3600),
				before: now,
			},
		},
		"timeframe and sort in the payload": {
			payload: `{"after":1749990000,"before":1749993600,"selections":{"__sort":["calls"]}}`,
			want: queryHistoryQuery{
				sort:   "calls",
				after:  at(-10000),
				before: at(-6400),
			},
		},
		"timeframe in the arguments": {
			args: []string{"after:1749990000", "before:1749993600"},
			want: queryHistoryQuery{
				after:  at(-10000),
				before: at(-6400),
			},
		},
		"relative timeframe": {
			args: []string{"after:-600", "before:-60"},
			want: queryHistoryQuery{
				after:  at(-660),
				before: at(-60),
			},
		},
		"only the end of the timeframe": {
			args: []string{"before:1749993600"},
			want: queryHistoryQuery{
				after:  at(-10000),
				before: at(-6400),
			},
		},
		"only the start of the timeframe": {
			args: []string{"after:1749990000"},
			want: queryHistoryQuery{
				after:  at(-10000),
				before: now,
			},
		},
		"start in the future": {
			args:    []string{"after:1750000600"},
			wantErr: "after must not be in the future",
		},
		"start after the end": {
			args:    []string{"after:1749993600", "before:1749990000"},
			wantErr: "after must not exceed before",
		},
		"timeframe is not a number": {
			args:    []string{"after:yesterday"},
			wantErr: "after must be integer Unix seconds or relative seconds",
		},
		"several sort columns": {
			payload: `{"selections":{"__sort":["calls","totalTime"]}}`,
			wantErr: "__sort requires one string value",
		},
		"payload is not an object": {
			payload: `[]`,
			wantErr: "expected a JSON object",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := parseQueryHistoryQuery(funcapi.RawMethodRequest{
				Args:    tc.args,
				Payload: []byte(tc.payload),
			}, now)
			if tc.wantErr != "" {
				assert.EqualError(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestQueryHistory_ReturnsQueriesOfTheTimeframe(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	first, last := int64(1_749_990_120_000), int64(1_749_993_000_500)
	start, end := int64(1_749_988_800_000), int64(1_749_995_200_000)
	expectQueryHistoryDatabases(mock, "shop")
	expectQueryHistoryColumns(
		mock,
		"runtime_stats_interval_id",
		"count_executions",
		"avg_duration",
		"last_execution_time",
	)
	expectQueryStoreActivity(mock, "shop", true).WithArgs(sql.Named("after", time.Unix(1_749_990_000, 0)))
	mock.ExpectQuery(`SELECT TOP 25 .+ FROM \[shop\]\.sys\.query_store_wait_stats.+ ORDER BY CASE @sort .+ WHEN 8 THEN CAST\(ranked\.\[lastExecution\] AS FLOAT\) .+ DESC`).
		WithArgs(
			sql.Named("sort", 8),
			sql.Named("after", time.Unix(1_749_990_000, 0)),
			sql.Named("before", time.Unix(1_749_993_600, 0)),
			sql.Named("startedBefore", time.Unix(1_749_993_564, 0)),
		).
		WillReturnRows(sqlmock.NewRows([]string{
			"queryHash", "query", "totalTime", "totalLockWait", "totalWait", "calls", "database", "implicitConversion",
			"lastExecution", "intervalStart", "intervalEnd", "avgTime", "lastPlan", "lastQuery", "capturesWaits",
		}).
			AddRow("0x01", "SELECT 1", 10.5, 0, 3, 4, "shop", nil, last, start, end, 2.625, 7, 70, 1).
			AddRow("0x02", strings.Repeat("x", maxQueryTextLength+1), 1, nil, nil, 1, "shop", nil, first, start, end, 1, 8, 80, 1),
		)
	mock.ExpectQuery(`query_plan .+ IN \(@p1,@p2\)`).WithArgs(7, 8).
		WillReturnRows(sqlmock.NewRows([]string{"plan_id", "ofColumn", "warnings"}).AddRow(7, 1, nil))

	response := callQueryHistory(t.Context(), db, QueryHistoryConfig{
		Limit: 25,
	}, funcapi.RawMethodRequest{
		Payload: []byte(`{"after":1749990000,"before":1749993600,"selections":{"__sort":["lastExecution"]}}`),
	})

	require.Equal(t, 200, response.Status, response.Message)
	normal := map[string]any{"severity": "normal"}
	assert.Equal(t, [][]any{
		{
			"0x01", "SELECT 1", 10.5, 0.0, 3.0, int64(4), "shop", "On a table column",
			last, start, end, 2.625, normal, "query:shop:7", statementID("shop", 70), "7",
		},
		{
			"0x02", strings.Repeat("x", maxQueryTextLength-3) + "...", 1.0, nil, nil, int64(1), "shop", nil,
			first, start, end, 1.0, normal, "query:shop:8", statementID("shop", 80), "8",
		},
	}, response.Data)
	assert.Equal(t, "Last Execution", response.DefaultSortColumn)
	assert.Equal(t, queryHistoryHelp, response.Help)
	assert.Len(t, response.Columns, 16)
	assert.Equal(t, false, response.Columns["rowId"].(map[string]any)["visible"])
	assert.Equal(t, true, response.Columns["rowId"].(map[string]any)["unique_key"])
	assert.Contains(t, response.Columns, "rowOptions")
	assert.NoError(t, funcapi.ValidateRowLinks(response.RowLinks, response.Columns, response.RequiredParams))
	var links []string
	for _, link := range response.RowLinks {
		links = append(links, link.Function)
	}
	assert.Equal(t, []string{queryPlanFunction, planHistoryFunction}, links)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQueryHistory_RanksDatabasesTogetherAndNamesTheMissing(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery(`HAS_DBACCESS\(name\) = 0`).
		WillReturnRows(databaseRows(
			databaseRow{name: "archive", offline: true, closed: true},
			databaseRow{name: "busy", reserved: true, closed: true},
			databaseRow{name: "closed", closed: true},
			databaseRow{name: "denied", lacks: "VIEW DATABASE STATE"},
			databaseRow{name: "hidden"},
			databaseRow{name: "idle"},
			databaseRow{name: "it's ]", reserved: true, onReplica: true},
			databaseRow{name: "old", off: true},
			databaseRow{name: "replica"},
			databaseRow{name: "secret"},
			databaseRow{name: "shop"},
			databaseRow{name: "strange"},
		))
	mock.ExpectQuery("sys.database_principals").WithArgs("VIEW DATABASE STATE").WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("monitoring"))
	// The first database that can be read tells the columns. One that cannot be read is not tried again.
	mock.ExpectQuery("query_store_wait_stats").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(`SELECT TOP 0 \* FROM \[hidden\]`).WillReturnError(errPermissionDenied)
	mock.ExpectQuery(`SELECT TOP 0 \* FROM \[idle\]`).
		WillReturnRows(sqlmock.NewRows([]string{"count_executions"}))

	columns := []string{"queryHash", "query", "calls", "database", "implicitConversion", "lastPlan", "lastQuery", "capturesWaits"}
	// An idle database has no message, unlike one that cannot be read.
	expectQueryStoreActivity(mock, "idle", false)
	expectQueryStoreActivity(mock, "it's ]", true)
	mock.ExpectQuery(`N'it''s \]' AS \[database\].+FROM \[it's \]\]\]`).
		WillReturnRows(sqlmock.NewRows(columns).
			AddRow("0x01", "second", 9, "it's ]", nil, 1, 10, 0).
			AddRow("0x02", "fourth", 2, "it's ]", nil, 2, 20, 0))
	expectQueryStoreActivity(mock, "replica", true).WillReturnError(errReplica)
	expectQueryStoreActivity(mock, "secret", true).WillReturnError(errNoUser)
	expectQueryStoreActivity(mock, "shop", true)
	mock.ExpectQuery(`SELECT TOP 3 .+ FROM \[shop\]`).
		WillReturnRows(sqlmock.NewRows(columns).
			AddRow("0x01", "first", 11, "shop", nil, 1, 10, 0).
			AddRow("0x01", "third", 5, "shop", nil, 2, 20, 0))
	expectQueryStoreActivity(mock, "strange", true)
	mock.ExpectQuery(`SELECT TOP 3 .+ FROM \[strange\]`).WillReturnError(mssqlDriver.Error{
		Number:  824,
		Message: "SQL Server detected a logical consistency-based I/O error",
	})
	mock.ExpectQuery(`query_plan.+FROM \[shop\].+ IN \(@p1,@p2\)`).
		WithArgs(1, 2).
		WillReturnError(context.DeadlineExceeded)
	mock.ExpectQuery(`query_plan.+FROM \[it's \]\]\].+ IN \(@p1\)`).
		WithArgs(1).
		WillReturnError(context.DeadlineExceeded)

	response := callQueryHistory(t.Context(), db, QueryHistoryConfig{
		Limit: 3,
	}, funcapi.RawMethodRequest{
		Payload: []byte(`{"selections":{"__sort":["calls"]}}`),
	})

	require.Equal(t, 200, response.Status, response.Message)
	assertQueryRowKeys(t, response)
	notice := func(id, text string) []any {
		return []any{nil, text, nil, nil, nil, map[string]any{"severity": "warning"}, id, noStatementID, nil}
	}
	normal := map[string]any{"severity": "normal"}
	assert.Equal(t, [][]any{
		notice("warning:0", missingNotOnline.of("archive")),
		notice("warning:1", missingReserved.of("busy")),
		notice("warning:2", missingDatabaseAccess("monitoring", queryHistoryName).of("closed", "secret")),
		notice("warning:3", deniedInDatabase("monitoring", "monitoring", "VIEW DATABASE STATE").of("denied")),
		notice(
			"warning:4",
			`No data from databases that failed with "The user does not have permission to perform this action.": hidden`,
		),
		notice("warning:5", missingReplica.of("replica")),
		notice(
			"warning:6",
			`No data from databases that failed with "SQL Server detected a logical consistency-based I/O error": strange`,
		),
		{"0x01", "first", int64(11), "shop", nil, normal, "query:shop:1", statementID("shop", 10), "1"},
		{"0x01", "second", int64(9), "it's ]", nil, normal, "query:it's ]:1", statementID("it's ]", 10), "1"},
		{"0x01", "third", int64(5), "shop", nil, normal, "query:shop:2", statementID("shop", 20), "2"},
	}, response.Data)
	assert.NotContains(t, response.Columns, "Total Wait")
	assert.Equal(t, queryHistoryHelp+"\n\nNo data from databases where Query Store is off: old.", response.Help)
	require.NoError(t, mock.ExpectationsWereMet())
}

// A database without wait statistics would otherwise look as if its queries never waited.
func TestQueryHistory_SortByWaitsNamesDatabasesWithoutThem(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	expectQueryHistoryDatabases(mock, "captured", "empty", "off", "off lately")
	expectQueryHistoryColumns(mock, "plan_id")
	columns := []string{
		"queryHash", "query", "totalLockWait", "totalWait", "database",
		"implicitConversion", "lastPlan", "lastQuery", "capturesWaits",
	}
	expectQueryStoreActivity(mock, "captured", true)
	mock.ExpectQuery(`FROM \[captured\]`).
		WillReturnRows(sqlmock.NewRows(columns).AddRow("0x01", "captured", nil, nil, "captured", nil, 1, 1, 1))
	expectQueryStoreActivity(mock, "empty", true)
	mock.ExpectQuery(`FROM \[empty\]`).WillReturnRows(sqlmock.NewRows(columns))
	expectQueryStoreActivity(mock, "off", true)
	mock.ExpectQuery(`FROM \[off\]`).
		WillReturnRows(sqlmock.NewRows(columns).AddRow("0x02", "off", nil, nil, "off", nil, 1, 1, 0))
	expectQueryStoreActivity(mock, "off lately", true)
	mock.ExpectQuery(`FROM \[off lately\]`).
		WillReturnRows(sqlmock.NewRows(columns).AddRow("0x03", "off lately", 7, 7, "off lately", nil, 1, 1, 0))
	for _, name := range []string{"off lately", "captured", "off"} {
		mock.ExpectQuery(`query_plan.+FROM \[` + name + `\]`).WillReturnError(context.DeadlineExceeded)
	}

	response := callQueryHistory(t.Context(), db, QueryHistoryConfig{}, funcapi.RawMethodRequest{
		Payload: []byte(`{"selections":{"__sort":["totalLockWait"]}}`),
	})

	require.Equal(t, 200, response.Status, response.Message)
	var texts []any
	for _, row := range response.Data.([][]any) {
		texts = append(texts, row[1])
	}
	assert.Equal(t, []any{missingWaits.of("off"), "off lately", "captured", "off"}, texts)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQueryHistory_PartialDatabaseReadCannotDisplaceReadableQueries(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	expectQueryHistoryDatabases(mock, "sales", "shop")
	expectQueryHistoryColumns(mock, "count_executions")
	columns := []string{
		"queryHash", "query", "totalLockWait", "totalWait", "calls", "database",
		"implicitConversion", "lastPlan", "lastQuery", "capturesWaits",
	}
	// SQL Server can fail after it has started returning results. Keep only complete reads.
	expectQueryStoreActivity(mock, "sales", true)
	mock.ExpectQuery(`SELECT TOP 2 .+LEFT\(qt.query_sql_text.+FROM \[sales\]`).
		WillReturnRows(sqlmock.NewRows(columns).
			AddRow("0x01", "first", 0.0, 1.0, 9, "sales", nil, 1, 10, 1).
			AddRow("0x04", "unread", 0.0, 1.0, 8, "sales", nil, 2, 20, 1).
			RowError(1, errReplica))
	expectQueryStoreActivity(mock, "shop", true)
	mock.ExpectQuery(`SELECT TOP 2 .+LEFT\(qt.query_sql_text.+FROM \[shop\]`).
		WillReturnRows(sqlmock.NewRows(columns).
			AddRow("0x02", "second", 0.0, 1.0, 2, "shop", nil, 1, 10, 1).
			AddRow("0x03", "third", 0.0, 1.0, 1, "shop", nil, 2, 20, 1))
	mock.ExpectQuery("query_plan").
		WillReturnRows(sqlmock.NewRows([]string{"plan_id", "column", "warnings"}).AddRow(1, 0, nil))

	response := callQueryHistory(t.Context(), db, QueryHistoryConfig{Limit: 2}, funcapi.RawMethodRequest{
		Args: []string{"__sort:calls"},
	})

	require.Equal(t, 200, response.Status, response.Message)
	assert.Equal(t, [][]any{
		{nil, missingReplica.of("sales"), nil, nil, nil, nil, nil, map[string]any{"severity": "warning"}, "warning:0", noStatementID, nil},
		{"0x02", "second", 0.0, 1.0, int64(2), "shop", "None", map[string]any{"severity": "normal"}, "query:shop:1", statementID("shop", 10), "1"},
		{"0x03", "third", 0.0, 1.0, int64(1), "shop", nil, map[string]any{"severity": "normal"}, "query:shop:2", statementID("shop", 20), "2"},
	}, response.Data)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQueryHistory_ReportsAllMissingDatabases(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	var dbs []databaseRow
	var names []string
	for i := range 200 {
		name := fmt.Sprintf("reporting_історія_%03d", i)
		names = append(names, name)
		dbs = append(dbs, databaseRow{
			name:    name,
			offline: true,
		})
	}
	dbs = append(dbs, databaseRow{
		name: "shop",
	})
	mock.ExpectQuery("HAS_DBACCESS").WillReturnRows(databaseRows(dbs...))
	expectQueryHistoryColumns(mock, "count_executions")
	expectQueryStoreActivity(mock, "shop", true)
	mock.ExpectQuery("SELECT TOP 500").WillReturnRows(sqlmock.NewRows([]string{"calls"}))

	response := callQueryHistory(t.Context(), db, QueryHistoryConfig{}, funcapi.RawMethodRequest{
		Args: []string{"__sort:calls"},
	})
	require.Equal(t, 200, response.Status, response.Message)
	assertQueryRowKeys(t, response)
	options := response.Columns["rowOptions"].(map[string]any)["index"].(int)
	var got []string
	for _, row := range response.Data.([][]any) {
		assert.Equal(t, map[string]any{"severity": "warning"}, row[options])
		text := row[1].(string)
		assert.LessOrEqual(t, len(text), maxQueryTextLength)
		list, ok := strings.CutPrefix(text, missingNotOnline.of(""))
		require.True(t, ok)
		got = append(got, strings.Split(strings.Replace(list, " and ", ", ", 1), ", ")...)
	}
	assert.Equal(t, names, got)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQueryStoreReader_LongServerErrorKeepsDatabaseNames(t *testing.T) {
	reader := &queryStoreReader{
		databases: []queryStoreDatabase{{name: "історія"}, {name: "shop"}},
	}
	err := reader.drop(t.Context(), reader.databases[0], mssqlDriver.Error{
		Number:  824,
		Message: strings.Repeat("і", maxQueryTextLength),
	})
	require.NoError(t, err)
	notices := reader.missing.texts()
	require.Len(t, notices, 1)
	assert.LessOrEqual(t, len(notices[0]), maxQueryTextLength)
	assert.True(t, strings.HasSuffix(notices[0], `...": історія`), notices[0])
}

func TestQueryHistory_ConversionFailureKeepsCompletedBatches(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()

	expectQueryHistoryDatabases(mock, "shop")
	expectQueryHistoryColumns(mock, "count_executions")
	const limit = queryStoreIDBatch + 1
	queries := sqlmock.NewRows([]string{
		"queryHash", "query", "totalLockWait", "totalWait", "calls", "database",
		"implicitConversion", "lastPlan", "lastQuery", "capturesWaits",
	})
	plans := sqlmock.NewRows([]string{"plan_id", "ofColumn", "warnings"})
	for plan := 1; plan <= limit; plan++ {
		queries.AddRow(
			fmt.Sprintf("0x%x", plan),
			fmt.Sprintf("SELECT %d", plan),
			nil,
			nil,
			limit+1-plan,
			"shop",
			nil,
			plan,
			plan,
			1,
		)
		if plan < limit {
			plans.AddRow(plan, 0, nil)
		}
	}
	expectQueryStoreActivity(mock, "shop", true)
	mock.ExpectQuery("SELECT TOP").WillReturnRows(queries)
	mock.ExpectQuery(fmt.Sprintf("query_plan.+@p%d\\)", queryStoreIDBatch)).WillReturnRows(plans)
	mock.ExpectQuery("query_plan").WithArgs(limit).WillReturnError(errReplica)

	response := callQueryHistory(t.Context(), db, QueryHistoryConfig{Limit: limit}, funcapi.RawMethodRequest{
		Args: []string{"__sort:calls"},
	})
	require.Equal(t, 200, response.Status, response.Message)
	rows := response.Data.([][]any)
	require.Len(t, rows, limit)
	index := response.Columns["Implicit Conversion"].(map[string]any)["index"].(int)
	for _, row := range rows[:limit-1] {
		assert.Equal(t, "None", row[index])
	}
	assert.Nil(t, rows[limit-1][index])
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestImplicitConversion(t *testing.T) {
	const (
		seek             = `<PlanAffectingConvert ConvertIssue="Seek Plan" Expression="[b].[w]=CONVERT_IMPLICIT(nvarchar(20),[a].[code],0)"></PlanAffectingConvert>`
		estimate         = `<PlanAffectingConvert ConvertIssue="Cardinality Estimate" Expression="CONVERT_IMPLICIT(int,[t].[code],0)"></PlanAffectingConvert>`
		explicitSeek     = `<PlanAffectingConvert ConvertIssue="Seek Plan" Expression="CONVERT(nvarchar(20),[t].[code],0)=[@1]"></PlanAffectingConvert>`
		parameter        = `<PlanAffectingConvert ConvertIssue="Seek Plan" Expression="CONVERT(decimal(12,3),[t].[code],0)=CONVERT_IMPLICIT(decimal(12,3),[@p],0)"></PlanAffectingConvert>`
		bothSides        = `<PlanAffectingConvert ConvertIssue="Seek Plan" Expression="CONVERT_IMPLICIT(nvarchar(20),[@p],0)=CONVERT_IMPLICIT(nvarchar(20),upper([t].[code]),0)"></PlanAffectingConvert>`
		explicitEstimate = `<PlanAffectingConvert ConvertIssue="Cardinality Estimate" Expression="CONVERT(int,[t].[code],0)"></PlanAffectingConvert>`
	)

	tests := map[string]struct {
		ofColumn bool
		warnings string
		want     string
	}{
		"nothing":                  {want: "None"},
		"column without a warning": {ofColumn: true, want: "On a table column"},
		"estimate":                 {ofColumn: true, warnings: estimate, want: "Can skew row estimates"},
		"seek after an estimate": {
			ofColumn: true,
			warnings: estimate + seek,
			want:     "Can prevent an index seek",
		},
		"parameter":                         {warnings: parameter, want: "None"},
		"parameter and column":              {warnings: bothSides, want: "Can prevent an index seek"},
		"only conversions of the query":     {warnings: explicitSeek + explicitEstimate, want: "None"},
		"seek is a conversion of the query": {warnings: explicitSeek + estimate, want: "Can skew row estimates"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, implicitConversion(tc.ofColumn, tc.warnings))
		})
	}
}

func TestQueryHistory_InfoOffersSortsOfTheServer(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()
	expectQueryHistoryDatabases(mock, "shop")
	expectQueryHistoryColumns(mock, "count_executions", "avg_duration", "first_execution_time", "last_execution_time")

	response := callQueryHistory(t.Context(), db, QueryHistoryConfig{}, funcapi.RawMethodRequest{
		Info: true,
		Args: []string{"info", "after:yesterday"},
	})

	require.Equal(t, 200, response.Status, response.Message)
	require.Len(t, response.RequiredParams, 1)
	var sorts []string
	for _, option := range response.RequiredParams[0].Options {
		sorts = append(sorts, option.ID)
	}
	assert.Equal(t, []string{"totalTime", "totalLockWait", "totalWait", "calls", "lastExecution", "avgTime"}, sorts)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQueryHistory_Errors(t *testing.T) {
	noAccess := missingDatabaseAccess("monitoring", queryHistoryName).of
	tests := map[string]struct {
		cfg         QueryHistoryConfig
		request     funcapi.RawMethodRequest
		prepare     func(sqlmock.Sqlmock)
		wantStatus  int
		wantMessage string
	}{
		"turned off": {
			cfg: QueryHistoryConfig{
				Disabled: true,
			},
			wantStatus:  503,
			wantMessage: "query-history function has been disabled in configuration",
		},
		"invalid timeframe": {
			request: funcapi.RawMethodRequest{
				Args: []string{"after:yesterday"},
			},
			wantStatus:  400,
			wantMessage: "after must be integer Unix seconds or relative seconds",
		},
		"server without Query Store": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("is_query_store_on").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
			},
			wantStatus:  503,
			wantMessage: "this server has no Query Store",
		},
		"Query Store off in every database": {
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryHistoryDatabases(m)
			},
			wantStatus:  503,
			wantMessage: "SET QUERY_STORE = ON",
		},
		"sort column the server does not have": {
			request: funcapi.RawMethodRequest{
				Args: []string{"__sort:avgLogBytes"},
			},
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryHistoryDatabases(m, "shop")
				expectQueryHistoryColumns(m, "count_executions", "avg_duration")
			},
			wantStatus:  400,
			wantMessage: `cannot sort by "avgLogBytes" on this server`,
		},
		"no access to any database": {
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryHistoryDatabases(m, "sales", "shop")
				m.ExpectQuery("query_store_wait_stats").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
				m.ExpectQuery("SELECT TOP 0").WillReturnError(errPermissionDenied)
				m.ExpectQuery("SELECT TOP 0").WillReturnError(errPermissionDenied)
			},
			wantStatus:  403,
			wantMessage: `failed with "The user does not have permission to perform this action.": sales and shop.`,
		},
		"no database online": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
				m.ExpectQuery("HAS_DBACCESS").WillReturnRows(databaseRows(databaseRow{
					name:    "shop",
					offline: true,
				}))
			},
			wantStatus:  503,
			wantMessage: missingNotOnline.of("shop"),
		},
		"no replica that can be read": {
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryHistoryDatabases(m, "sales", "shop")
				m.ExpectQuery("query_store_wait_stats").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
				m.ExpectQuery("SELECT TOP 0").WillReturnError(errReplica)
				m.ExpectQuery("SELECT TOP 0").WillReturnError(errReplica)
			},
			wantStatus:  503,
			wantMessage: missingReplica.of("sales", "shop"),
		},
		"one replica and one database without a user": {
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryHistoryDatabases(m, "sales", "shop")
				m.ExpectQuery("query_store_wait_stats").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
				m.ExpectQuery("SELECT TOP 0").WillReturnError(errReplica)
				m.ExpectQuery("SELECT TOP 0").WillReturnError(errNoUser)
			},
			wantStatus:  403,
			wantMessage: missingReplica.of("sales") + ". " + noAccess("shop"),
		},
		"no access to any database any more": {
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryHistoryDatabases(m, "sales", "shop")
				expectQueryHistoryColumns(m, "count_executions", "avg_duration")
				expectQueryStoreActivity(m, "sales", true).WillReturnError(errNoUser)
				expectQueryStoreActivity(m, "shop", true).WillReturnError(errNoUser)
			},
			wantStatus:  403,
			wantMessage: noAccess("sales", "shop"),
		},
		"query fails": {
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryHistoryDatabases(m, "shop")
				expectQueryHistoryColumns(m, "count_executions", "avg_duration")
				expectQueryStoreActivity(m, "shop", true)
				m.ExpectQuery("SELECT TOP 500").WillReturnError(errors.New("connection reset"))
			},
			wantStatus:  500,
			wantMessage: "failed to read Query Store: connection reset",
		},
		"query times out": {
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryHistoryDatabases(m, "shop")
				expectQueryHistoryColumns(m, "count_executions", "avg_duration")
				expectQueryStoreActivity(m, "shop", true)
				m.ExpectQuery("SELECT TOP 500").WillReturnError(context.DeadlineExceeded)
			},
			wantStatus:  504,
			wantMessage: "functions.query_history.timeout",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
			require.NoError(t, err)
			defer db.Close()
			if tc.prepare != nil {
				tc.prepare(mock)
			}

			response := callQueryHistory(t.Context(), db, tc.cfg, tc.request)

			assert.Equal(t, tc.wantStatus, response.Status)
			assert.Contains(t, response.Message, tc.wantMessage)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// Warnings have no hash, and distinct queries can have the same hash even
// within one database. Exercise the key the response actually advertises.
func assertQueryRowKeys(t *testing.T, response *funcapi.FunctionResponse) {
	t.Helper()
	var keys []string
	for name, column := range response.Columns {
		if column.(map[string]any)["unique_key"] == true {
			keys = append(keys, name)
		}
	}
	require.Len(t, keys, 1)
	index := response.Columns[keys[0]].(map[string]any)["index"].(int)
	seen := make(map[string]bool)
	for _, row := range response.Data.([][]any) {
		require.Len(t, row, len(response.Columns))
		id, _ := row[index].(string)
		require.NotEmpty(t, id)
		require.False(t, seen[id], "duplicate row key %v", id)
		seen[id] = true
	}
}

// callQueryHistory sends the request through the router, as the framework does.
func callQueryHistory(
	ctx context.Context,
	db Queryer,
	cfg QueryHistoryConfig,
	request funcapi.RawMethodRequest,
) *funcapi.FunctionResponse {
	handler := NewRouter(&testDeps{
		db: db,
	}, logger.New(), FunctionsConfig{
		QueryHistory: cfg,
	})
	request.Method = "query-history"
	return handler.(funcapi.RawMethodHandler).HandleRaw(ctx, request)
}

var (
	errPermissionDenied = mssqlDriver.Error{
		Number:  297,
		Message: "The user does not have permission to perform this action.",
	}
	errReplica = mssqlDriver.Error{
		Number:  976,
		Message: "The target database, 'x', is participating in an availability group",
	}
	errNoUser = mssqlDriver.Error{
		Number:  916,
		Message: `The server principal "netdata" is not able to access the database "x" under the current security context.`,
	}
)

// expectQueryHistoryDatabases expects the reads that find databases, which are online and free.
func expectQueryHistoryDatabases(mock sqlmock.Sqlmock, names ...string) {
	expectQueryStoreDatabases(mock, names, nil)
}

// expectQueryStoreDatabases is expectQueryHistoryDatabases with databases where Query Store is off.
func expectQueryStoreDatabases(mock sqlmock.Sqlmock, on, off []string) {
	mock.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	var databases []databaseRow
	for _, name := range on {
		databases = append(databases, databaseRow{
			name: name,
		})
	}
	for _, name := range off {
		databases = append(databases, databaseRow{
			name: name,
			off:  true,
		})
	}
	mock.ExpectQuery(`HAS_DBACCESS\(name\) = 0`).WillReturnRows(databaseRows(databases...))
}

// expectQueryHistoryColumns expects the reads that find the columns, on a server with wait statistics.
// expectQueryStoreActivity expects the question whether the database ran a query in the timeframe.
func expectQueryStoreActivity(mock sqlmock.Sqlmock, database string, active bool) *sqlmock.ExpectedQuery {
	return mock.ExpectQuery(
		"EXISTS .+ FROM " + regexp.QuoteMeta(databasePrefix(database)) + "sys.query_store_runtime_stats WHERE last_execution_time >= @after",
	).WillReturnRows(sqlmock.NewRows([]string{"active"}).AddRow(active))
}

func expectQueryHistoryColumns(mock sqlmock.Sqlmock, columns ...string) {
	mock.ExpectQuery("query_store_wait_stats").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery("SELECT TOP 0").WillReturnRows(sqlmock.NewRows(columns))
}
