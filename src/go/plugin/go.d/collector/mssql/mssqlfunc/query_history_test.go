// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"errors"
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
	expectQueryStoreColumns(mock, "count_executions", "avg_duration", "first_execution_time", "last_execution_time")
	mock.ExpectQuery(`SELECT TOP 25 \* FROM .+ ORDER BY \[lastExecution\] DESC`).
		WithArgs(sql.Named("after", time.Unix(1_749_990_000, 0)), sql.Named("before", time.Unix(1_749_993_600, 0))).
		WillReturnRows(sqlmock.NewRows([]string{
			"queryHash", "query", "database", "firstExecution", "lastExecution", "calls", "totalTime", "avgTime",
		}).AddRow("0x01", "SELECT 1", "shop", first, last, 4, 10.5, 2.625))

	response := callQueryHistory(t.Context(), db, QueryHistoryConfig{
		Limit: 25,
	}, funcapi.RawMethodRequest{
		Payload: []byte(`{"after":1749990000,"before":1749993600,"selections":{"__sort":["lastExecution"]}}`),
	})

	require.Equal(t, 200, response.Status, response.Message)
	assert.Equal(t, [][]any{{"0x01", "SELECT 1", "shop", first, last, int64(4), 10.5, 2.625}}, response.Data)
	assert.Equal(t, "totalTime", response.DefaultSortColumn)
	assert.Equal(t, queryHistoryHelp, response.Help)
	assert.Contains(t, response.Columns, "firstExecution")
	assert.Contains(t, response.Columns, "lastExecution")
	require.NoError(t, mock.ExpectationsWereMet())
}

// Every database is read by a statement inside a string, so the timeframe must be passed into it.
func TestQueryHistorySQL_SelectsTheTimeframe(t *testing.T) {
	for name, info := range map[string]ServerInfo{
		"SQL Server":         {MajorVersion: 16},
		"Azure SQL Database": {AzureSQLDatabase: true},
	} {
		t.Run(name, func(t *testing.T) {
			store := newQueryStore(&testDeps{
				info: info,
			})
			statement := strings.Join(strings.Fields(store.buildSQL(queryHistoryColumns, "calls", queryStoreTimeRange, 10)), " ")

			for _, part := range []string{
				"rsi.start_time < @before AND rsi.end_time > @after",
				"rs.first_execution_time < @before AND rs.last_execution_time >= @after",
				"DATEDIFF_BIG(MILLISECOND, " + sqlUnixEpoch + ", MIN(rs.first_execution_time)) AS [firstExecution]",
				"DATEDIFF_BIG(MILLISECOND, " + sqlUnixEpoch + ", MAX(rs.last_execution_time)) AS [lastExecution]",
			} {
				assert.Contains(t, statement, part)
			}
			if !info.AzureSQLDatabase {
				assert.Contains(t, statement, "EXEC sp_executesql @sql, N'@after DATETIMEOFFSET, @before DATETIMEOFFSET', @after, @before;")
			}
		})
	}
}

func TestQueryHistory_InfoOffersSortsOfTheServer(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()
	expectQueryStoreColumns(mock, "count_executions", "avg_duration", "first_execution_time", "last_execution_time")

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
	assert.Equal(t, []string{"lastExecution", "calls", "totalTime", "avgTime"}, sorts)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQueryHistory_Errors(t *testing.T) {
	permissionDenied := mssqlDriver.Error{
		Number:  297,
		Message: "The user does not have permission to perform this action.",
	}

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
				m.ExpectQuery("is_query_store_on").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
				m.ExpectQuery("SELECT TOP 1 name").WillReturnError(sql.ErrNoRows)
			},
			wantStatus:  503,
			wantMessage: "SET QUERY_STORE = ON",
		},
		"sort column the server does not have": {
			request: funcapi.RawMethodRequest{
				Args: []string{"__sort:avgLogBytes"},
			},
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryStoreColumns(m, "count_executions", "avg_duration")
			},
			wantStatus:  400,
			wantMessage: `cannot sort by "avgLogBytes" on this server`,
		},
		"no access to the first database": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("is_query_store_on").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
				m.ExpectQuery("SELECT TOP 1 name").WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("shop"))
				m.ExpectQuery("SELECT TOP 0").WillReturnError(permissionDenied)
			},
			wantStatus:  403,
			wantMessage: "a database user for the monitoring login in every user database",
		},
		"no access to another database": {
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryStoreColumns(m, "count_executions", "avg_duration")
				m.ExpectQuery("SELECT TOP 500").WillReturnError(permissionDenied)
			},
			wantStatus:  403,
			wantMessage: "a database user for the monitoring login in every user database",
		},
		"query fails": {
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryStoreColumns(m, "count_executions", "avg_duration")
				m.ExpectQuery("SELECT TOP 500").WillReturnError(errors.New("connection reset"))
			},
			wantStatus:  500,
			wantMessage: "failed to read Query Store: connection reset",
		},
		"query times out": {
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryStoreColumns(m, "count_executions", "avg_duration")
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

func expectQueryStoreColumns(mock sqlmock.Sqlmock, columns ...string) {
	mock.ExpectQuery("is_query_store_on").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery("SELECT TOP 1 name").WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("shop"))
	mock.ExpectQuery("SELECT TOP 0").WillReturnRows(sqlmock.NewRows(columns))
}
