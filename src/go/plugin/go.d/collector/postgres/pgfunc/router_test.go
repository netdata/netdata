// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFunctions_QueryErrors(t *testing.T) {
	// The request reaches a handler only as a cancellation: the only deadline a handler sees is the Function timeout.
	const timeout = 50 * time.Millisecond
	type testCase struct {
		cfg        Config
		ctx        func() (context.Context, context.CancelFunc)
		holdConn   bool  // another request holds the only Function connection
		queryErr   error // the first query fails with this error
		wantStatus int
		wantInMsg  string
	}
	canceled := func() (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx, cancel
	}
	background := func() (context.Context, context.CancelFunc) { return context.Background(), func() {} }

	tests := map[string]testCase{
		"request canceled": {
			cfg: Config{Timeout: time.Second}, ctx: canceled, wantStatus: 499, wantInMsg: "canceled",
		},
		"job timeout while the connection is held": {
			cfg: Config{Timeout: timeout}, ctx: background, holdConn: true, wantStatus: 504,
			wantInMsg: "the Function timeout is 50ms (timeout)",
		},
		"query error": {
			cfg: Config{Timeout: time.Second}, ctx: background, queryErr: errors.New("permission denied"),
			wantStatus: 500, wantInMsg: "permission denied",
		},
		"PostgreSQL canceled the operation": {
			cfg: Config{Timeout: time.Second}, ctx: background,
			queryErr:   fmt.Errorf("executing query: %w", &pgconn.PgError{Code: "57014", Message: "canceling statement due to user request"}),
			wantStatus: 504, wantInMsg: "canceling statement due to user request",
		},
	}

	for _, method := range []string{topQueriesMethodID, runningQueriesMethodID} {
		for name, tc := range tests {
			t.Run(method+"/"+name, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				require.NoError(t, err)
				defer func() { _ = db.Close() }()
				db.SetMaxOpenConns(1)
				if tc.queryErr != nil {
					if method == topQueriesMethodID {
						// MethodParams fails to detect the view, then Handle detects again and reports why.
						for range 2 {
							mock.ExpectQuery(".").WillReturnError(tc.queryErr)
						}
					} else {
						mock.ExpectQuery(".").WillReturnError(tc.queryErr)
					}
				}
				if tc.holdConn {
					conn, err := db.Conn(context.Background())
					require.NoError(t, err)
					defer func() { _ = conn.Close() }()
				}
				r := NewRouter(testDeps{db: db}, tc.cfg)

				ctx, cancel := tc.ctx()
				defer cancel()
				start := time.Now()
				resp := callInFrameworkOrder(ctx, r, method)

				assert.Equal(t, tc.wantStatus, resp.Status, resp.Message)
				assert.Contains(t, resp.Message, tc.wantInMsg)
				assert.Less(t, time.Since(start), 5*time.Second, "the request must be bounded")
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}
	}
}

func TestFunctionTimeout_ContextErrors(t *testing.T) {
	live := context.Background()
	canceled, cancel := context.WithCancel(live)
	cancel()
	expired, stop := context.WithDeadline(live, time.Now().Add(-time.Second))
	defer stop()
	serverErr := &pgconn.PgError{Code: "57014", Message: "canceling statement due to user request"}

	for _, tc := range []struct {
		name    string
		ctx     context.Context
		err     error
		status  int
		message string
	}{
		{"caller canceled, server canceled", canceled, serverErr, 499, "query canceled"},
		{"deadline expired, server canceled", expired, serverErr, 504, "the Function timeout"},
		{"caller canceled, driver timed out", canceled, context.DeadlineExceeded, 499, "query canceled"},
		{"driver canceled", live, context.Canceled, 499, "query canceled"},
		{"driver timed out", live, context.DeadlineExceeded, 504, "the Function timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := (Config{}).runningQueriesTimeout().queryError(tc.ctx, fmt.Errorf("driver: %w", tc.err), "reading rows")
			require.Equal(t, tc.status, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.message)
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
		expectStatsSource(mock, queryStatsSource{})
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
	cols, err := availableTopQueriesColumns(pgssSource, pgssColumns111)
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
	cols, err := availableTopQueriesColumns(pgssSource, pgssColumns111)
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

	// SELECT is granted on the view: the next data request detects it again and returns rows.
	expectStatsSource(mock, pgssSource)
	expectViewColumns(mock, pgssSource, pgssColumns111)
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

// callInFrameworkOrder calls a method the way the jobmgr Functions controller does: under one deadline from
// MethodTimeout, a deadline that passed during MethodParams becomes a 504 and a MethodParams error a 503, the declared
// required params are merged with the returned ones, then Handle runs.
func callInFrameworkOrder(ctx context.Context, r *Router, method string) *funcapi.FunctionResponse {
	ctx, cancel := funcapi.WithMethodTimeout(ctx, r, method)
	defer cancel()
	params, err := r.MethodParams(ctx, method)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		if err != nil {
			return funcapi.ErrorResponse(504, "method %q timed out while providing parameters: %v", method, err)
		}
		return funcapi.ErrorResponse(504, "method %q timed out while providing parameters", method)
	}
	if err != nil {
		return funcapi.ErrorResponse(503, "method %q cannot provide parameters: %v", method, err)
	}
	for _, m := range Methods() {
		if m.ID == method {
			params = funcapi.MergeParamConfigs(m.RequiredParams, params)
		}
	}
	return r.Handle(ctx, method, funcapi.ResolveParams(params, nil))
}

func TestFunctions_BeforePoolExists(t *testing.T) {
	r := NewRouter(testDeps{}, Config{Timeout: time.Second})
	for _, method := range []string{topQueriesMethodID, runningQueriesMethodID} {
		resp := r.Handle(context.Background(), method, funcapi.ResolvedParams{})
		assert.Equal(t, 503, resp.Status, method)
	}
}
