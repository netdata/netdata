// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql/driver"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveSortColumn(t *testing.T) {
	pgsm, err := availableColumns(pgsmSource, pgsmColumns24)
	require.NoError(t, err)
	pgss, err := availableColumns(pgssSource, pgssColumns17)
	require.NoError(t, err)

	tests := map[string]struct {
		cols      []statementColumn
		requested string
		want      string
	}{
		"sort option":                       {cols: pgss, requested: "calls", want: "calls"},
		"empty falls back to the default":   {cols: pgss, requested: "", want: "totalTime"},
		"non-option column is not accepted": {cols: pgss, requested: "query", want: "totalTime"},
		"injection attempt":                 {cols: pgss, requested: `calls" DESC; DROP TABLE x; --`, want: "totalTime"},
		"option the source lacks":           {cols: pgss, requested: "cpuUserTime", want: "totalTime"},
		"pg_stat_monitor option":            {cols: pgsm, requested: "cpuUserTime", want: "cpuUserTime"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, resolveSortColumn(tc.requested, tc.cols).Name)
		})
	}
}

func TestFuncTopQueries_Handle(t *testing.T) {
	r, mock := newMockRouter(t)
	cols, err := availableColumns(pgssSource, pgssColumns111)
	require.NoError(t, err)

	names := make([]string, len(cols))
	row := func(dbid, userid int, query string) []driver.Value {
		values := make([]driver.Value, len(cols))
		for i, col := range cols {
			names[i] = col.Name
			switch col.Name {
			case "rowId":
				values[i] = fmt.Sprintf("[%d, %d, 42, true]", dbid, userid)
			case "query":
				values[i] = query
			case "database", "user", "queryid", "toplevel":
				values[i] = fmt.Sprintf("%s-%d", col.Name, dbid)
			default:
				if col.Type == funcapi.FieldTypeInteger {
					values[i] = int64(dbid)
				} else {
					values[i] = float64(userid)
				}
			}
		}
		return values
	}
	first, second := row(1, 10, "SELECT 1"), row(2, 10, "SELECT 1")

	// Every read detects the view and its columns.
	for _, sort := range []string{"totalTime", "calls"} {
		expectStatsSource(mock, pgssSource)
		expectViewColumns(mock, pgssSource, pgssColumns111)
		mock.ExpectQuery(`GROUP BY s\.dbid, s\.userid, s\.queryid, s\.toplevel\s.*ORDER BY q\."` + sort + `" DESC`).
			WillReturnRows(sqlmock.NewRows(names).AddRow(first...).AddRow(second...))
	}

	for _, sort := range []string{"", "calls"} {
		params := funcapi.ResolveParams(Methods()[0].RequiredParams, map[string][]string{paramSort: {sort}})
		resp := r.Handle(context.Background(), topQueriesMethodID, params)
		require.Equal(t, 200, resp.Status, resp.Message)
		assert.Equal(t, "totalTime", resp.DefaultSortColumn)

		rowID := resp.Columns["rowId"].(map[string]any)
		assert.Equal(t, true, rowID["unique_key"])
		assert.Equal(t, false, rowID["visible"])
		assert.Equal(t, 0, rowID["index"])
		assert.Equal(t, false, resp.Columns["queryid"].(map[string]any)["unique_key"])
		assert.Contains(t, resp.Columns, "toplevel")

		data := resp.Data.([][]any)
		require.Len(t, data, 2)
		assert.Equal(t, statementOptionID("[1, 10, 42, true]"), data[0][0], "the Row ID is the Query Plan statement choice")
		assert.Equal(t, statementOptionID("[2, 10, 42, true]"), data[1][0])
		assert.Equal(t, []funcapi.RowLink{{
			Name:     "Query Plan",
			Help:     "Show the plan of this statement",
			Function: "postgres:query-plan",
			Selections: []funcapi.RowLinkSelection{
				{Param: funcapi.JobParamID, Selection: funcapi.JobParamID},
				{Param: paramStatement, Column: "rowId"},
			},
		}}, resp.RowLinks)
		require.NoError(t, funcapi.ValidateRowLinks(resp.RowLinks, resp.Columns, resp.RequiredParams))
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestFuncTopQueries_NoQueryPlanLinkWhenQueryPlanIsOff(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	cfg := Config{Timeout: time.Second}
	cfg.Functions.QueryPlan.Disabled = true
	r := NewRouter(testDeps{db: db}, cfg)

	cols, err := availableColumns(pgssSource, pgssColumns111)
	require.NoError(t, err)
	names := make([]string, len(cols))
	values := make([]driver.Value, len(cols))
	for i, col := range cols {
		names[i] = col.Name
		switch col.Type {
		case funcapi.FieldTypeInteger:
			values[i] = int64(1)
		case funcapi.FieldTypeFloat, funcapi.FieldTypeDuration:
			values[i] = float64(1)
		default:
			values[i] = "1"
		}
	}
	expectStatsSource(mock, pgssSource)
	expectViewColumns(mock, pgssSource, pgssColumns111)
	mock.ExpectQuery(`ORDER BY q\."totalTime" DESC`).WillReturnRows(sqlmock.NewRows(names).AddRow(values...))

	params := funcapi.ResolveParams(Methods()[0].RequiredParams, map[string][]string{})
	resp := r.Handle(context.Background(), topQueriesMethodID, params)
	require.Equal(t, 200, resp.Status, resp.Message)
	assert.Empty(t, resp.RowLinks)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestFuncTopQueries_RowIDFollowsTheView(t *testing.T) {
	withoutToplevel := maps.Clone(pgssColumns111)
	delete(withoutToplevel, "toplevel")

	type detection struct {
		src   statsView
		cols  map[string]bool
		rowID string // the Row ID expression the request must use
	}
	tests := map[string]struct {
		first, second detection
	}{
		"SELECT on toplevel granted after the first request": {
			first:  detection{src: pgssSource, cols: withoutToplevel, rowID: `json_build_array\(q\.k_dbid, q\.k_userid, q\.k_queryid\)`},
			second: detection{src: pgssSource, cols: pgssColumns111, rowID: `json_build_array\(q\.k_dbid, q\.k_userid, q\.k_queryid, q\.k_toplevel\)`},
		},
		"pg_stat_monitor installed beside pg_stat_statements": {
			first: detection{src: pgssSource, cols: pgssColumns111, rowID: `json_build_array\(q\.k_dbid, q\.k_userid, q\.k_queryid, q\.k_toplevel\)`},
			second: detection{
				src:   pgsmSource,
				cols:  pgsmColumns24,
				rowID: `json_build_array\(q\.k_dbid, q\.k_userid, q\.k_queryid, q\.k_toplevel, q\.k_application_name, q\.k_client_ip\)`,
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r, mock := newMockRouter(t)
			for _, d := range []detection{tc.first, tc.second} {
				cols, err := availableColumns(d.src, d.cols)
				require.NoError(t, err)
				names := make([]string, len(cols))
				for i, col := range cols {
					names[i] = col.Name
				}
				expectStatsSource(mock, d.src)
				expectViewColumns(mock, d.src, d.cols)
				if d.src == pgsmSource {
					expectRetainedBuckets(mock, 600)
				}
				mock.ExpectQuery(d.rowID).WillReturnRows(sqlmock.NewRows(names))
			}

			for range 2 {
				resp := r.Handle(context.Background(), topQueriesMethodID, funcapi.ResolvedParams{})
				require.Equal(t, 200, resp.Status, resp.Message)
			}
			require.NoError(t, mock.ExpectationsWereMet(), "each request uses the identity of the view it finds")
		})
	}
}

func TestFuncTopQueries_DetectsAgain(t *testing.T) {
	cols, err := availableColumns(pgssSource, pgssColumns111)
	require.NoError(t, err)
	names := make([]string, len(cols))
	for i, col := range cols {
		names[i] = col.Name
	}
	updated := func(mock sqlmock.Sqlmock) {
		expectViewColumns(mock, pgssSource, pgssColumns111)
		mock.ExpectQuery(`GROUP BY`).WillReturnRows(sqlmock.NewRows(names))
	}

	tests := map[string]struct {
		first       func(mock sqlmock.Sqlmock)
		second      func(mock sqlmock.Sqlmock)
		wantInFirst string
	}{
		"extension updated between the column read and the query": {
			first: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgssSource)
				expectViewColumns(mock, pgssSource, pgssColumns18)
				mock.ExpectQuery(`GROUP BY`).WillReturnError(&pgconn.PgError{Code: "42703", Message: `column s.blk_read_time does not exist`})
			},
			second: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgssSource)
				updated(mock)
			},
			wantInFirst: "blk_read_time",
		},
		"extension dropped and the other one installed": {
			first: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgsmSource)
				expectViewColumns(mock, pgsmSource, pgsmColumns24)
				expectRetainedBuckets(mock, 600)
				mock.ExpectQuery(`GROUP BY`).WillReturnError(&pgconn.PgError{Code: "42P01", Message: `relation "public.pg_stat_monitor" does not exist`})
			},
			second: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgssSource)
				updated(mock)
			},
			wantInFirst: "does not exist",
		},
		"view columns not visible at first": {
			first: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgssSource)
				expectViewColumns(mock, pgssSource, nil)
			},
			second: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgssSource)
				updated(mock)
			},
			wantInFirst: "cannot read",
		},
		"only identity columns readable, then SELECT granted on the view": {
			first: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgssSource)
				expectViewColumns(mock, pgssSource, viewColumns("dbid userid queryid query toplevel"))
			},
			second: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgssSource)
				updated(mock)
			},
			wantInFirst: "cannot read",
		},
		"view not visible, then the extension dropped and the other one installed": {
			first: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgsmSource)
				expectViewColumns(mock, pgsmSource, nil)
			},
			second: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgssSource)
				updated(mock)
			},
			wantInFirst: "cannot read",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r, mock := newMockRouter(t)
			tc.first(mock)
			tc.second(mock)

			resp := r.Handle(context.Background(), topQueriesMethodID, funcapi.ResolvedParams{})
			assert.Equal(t, 500, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.wantInFirst)

			resp = r.Handle(context.Background(), topQueriesMethodID, funcapi.ResolvedParams{})
			assert.Equal(t, 200, resp.Status, resp.Message)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestFunctions_TopQueriesTimeoutOption(t *testing.T) {
	db, _, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(context.Background())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	const timeout = 100 * time.Millisecond
	cfg := Config{Timeout: time.Minute}
	cfg.Functions.TopQueries.Timeout = confopt.Duration(timeout)
	r := NewRouter(testDeps{db: db}, cfg)

	start := time.Now()
	resp := callInFrameworkOrder(context.Background(), r, topQueriesMethodID)
	assert.Equal(t, 504, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "(functions.top_queries.timeout)")
	assert.Less(t, time.Since(start), 2*timeout, "one request waits for the connection within one timeout")
}

func TestFunctions_TopQueriesNoExtension(t *testing.T) {
	r, mock := newMockRouter(t)
	// MethodParams falls back to the declared options. Handle checks again and reports what to install.
	for range 2 {
		expectStatsSource(mock, statsView{})
	}

	resp := callInFrameworkOrder(context.Background(), r, topQueriesMethodID)

	assert.Equal(t, 503, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "CREATE EXTENSION pg_stat_statements")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestFunctions_TopQueriesParamsDetectedFirst(t *testing.T) {
	sortOptions := func(params []funcapi.ParamConfig) []string {
		var options []string
		for _, param := range params {
			if param.ID == paramSort {
				for _, opt := range param.Options {
					options = append(options, opt.ID)
				}
			}
		}
		return options
	}
	cols, err := availableColumns(pgssSource, pgssColumns111)
	require.NoError(t, err)
	names := make([]string, len(cols))
	for i, col := range cols {
		names[i] = col.Name
	}

	// The first request, an info request for example, detects the view: its options are those of the view.
	r, mock := newMockRouter(t)
	expectStatsSource(mock, pgssSource)
	expectViewColumns(mock, pgssSource, pgssColumns111)
	params, err := r.MethodParams(context.Background(), topQueriesMethodID)
	require.NoError(t, err)

	// The data request lists the options detected before and detects the view again for its rows.
	expectStatsSource(mock, pgssSource)
	expectViewColumns(mock, pgssSource, pgssColumns111)
	mock.ExpectQuery(`GROUP BY`).WillReturnRows(sqlmock.NewRows(names))
	resp := callInFrameworkOrder(context.Background(), r, topQueriesMethodID)
	require.Equal(t, 200, resp.Status, resp.Message)

	for name, options := range map[string][]string{"MethodParams": sortOptions(params), "data response": sortOptions(resp.RequiredParams)} {
		assert.Contains(t, options, "totalTime", name)
		assert.NotContains(t, options, "cpuUserTime", "%s: pg_stat_monitor-only sort options are not offered", name)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestFunctions_TopQueriesInfoDoesNotKeepAnUnreadableView(t *testing.T) {
	cols, err := availableColumns(pgssSource, pgssColumns111)
	require.NoError(t, err)
	names := make([]string, len(cols))
	for i, col := range cols {
		names[i] = col.Name
	}

	// An info request finds the view unreadable: the declared options apply.
	r, mock := newMockRouter(t)
	expectStatsSource(mock, pgssSource)
	expectViewColumns(mock, pgssSource, nil)
	params, err := r.MethodParams(context.Background(), topQueriesMethodID)
	require.NoError(t, err)
	assert.Nil(t, params)

	// SELECT is granted on the view: the next data request detects it for its options and for its rows, and
	// returns rows.
	for range 2 {
		expectStatsSource(mock, pgssSource)
		expectViewColumns(mock, pgssSource, pgssColumns111)
	}
	mock.ExpectQuery(`GROUP BY`).WillReturnRows(sqlmock.NewRows(names))
	resp := callInFrameworkOrder(context.Background(), r, topQueriesMethodID)
	assert.Equal(t, 200, resp.Status, resp.Message)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestFunctions_TopQueriesUnsupportedSort(t *testing.T) {
	// MethodParams could not detect the view, so the request was validated against the declared options.
	r, mock := newMockRouter(t)
	expectStatsSource(mock, pgssSource)
	expectViewColumns(mock, pgssSource, pgssColumns111)

	params := funcapi.ResolveParams(Methods()[0].RequiredParams, map[string][]string{paramSort: {"cpuUserTime"}})
	resp := r.Handle(context.Background(), topQueriesMethodID, params)

	assert.Equal(t, 400, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, `"cpuUserTime" is not supported by pg_stat_statements`)
	require.NoError(t, mock.ExpectationsWereMet())
}
