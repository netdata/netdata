// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFunctions_QueryErrors(t *testing.T) {
	const timeout = 50 * time.Millisecond
	type testCase struct {
		cfg        Config
		ctx        func() (context.Context, context.CancelFunc)
		holdConn   bool  // another request holds the only Function connection
		queryErr   error // the first query fails with this error
		wantStatus int
		wantInMsg  string
	}
	expired := func() (context.Context, context.CancelFunc) {
		return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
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
		"request deadline passed": {
			cfg: Config{Timeout: time.Second}, ctx: expired, wantStatus: 504, wantInMsg: "request deadline",
		},
		"job timeout while the connection is held": {
			cfg: Config{Timeout: timeout}, ctx: background, holdConn: true, wantStatus: 504, wantInMsg: "(timeout)",
		},
		"query error": {
			cfg: Config{Timeout: time.Second}, ctx: background, queryErr: errors.New("permission denied"),
			wantStatus: 500, wantInMsg: "permission denied",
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
					// A failed top-queries detection in MethodParams runs again in Handle.
					for range map[string]int{topQueriesMethodID: 2, runningQueriesMethodID: 1}[method] {
						mock.ExpectQuery(".").WillReturnError(tc.queryErr)
					}
				}
				if tc.holdConn {
					conn, err := db.Conn(context.Background())
					require.NoError(t, err)
					defer func() { _ = conn.Close() }()
				}
				r := newRouter(testDeps{db: db}, tc.cfg)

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

func TestFunctions_TopQueriesTimeoutOption(t *testing.T) {
	db, _, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(context.Background())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	cfg := Config{Timeout: time.Minute}
	cfg.Functions.TopQueries.Timeout = confopt.Duration(50 * time.Millisecond)
	r := newRouter(testDeps{db: db}, cfg)

	resp := callInFrameworkOrder(context.Background(), r, topQueriesMethodID)
	assert.Equal(t, 504, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "(functions.top_queries.timeout)")
}

func TestFunctions_TopQueriesNoExtension(t *testing.T) {
	r, mock := newMockRouter(t)
	expectStatsSource(mock) // MethodParams
	expectStatsSource(mock) // Handle: a negative result is not cached

	resp := callInFrameworkOrder(context.Background(), r, topQueriesMethodID)

	assert.Equal(t, 503, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "CREATE EXTENSION pg_stat_statements")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestFunctions_TopQueriesParamsAfterDetection(t *testing.T) {
	r, mock := newMockRouter(t)
	expectStatsSource(mock, pgssSource)
	expectViewColumns(mock, pgssSource, pgssColumns111)

	params, err := r.MethodParams(context.Background(), topQueriesMethodID)
	require.NoError(t, err)
	require.Len(t, params, 1)
	assert.Equal(t, paramSort, params[0].ID)
	var options []string
	for _, opt := range params[0].Options {
		options = append(options, opt.ID)
	}
	assert.Contains(t, options, "totalTime")
	assert.NotContains(t, options, "cpuUserTime", "pg_stat_monitor-only sort options are not offered")
	require.NoError(t, mock.ExpectationsWereMet())
}

// callInFrameworkOrder calls a method the way the jobmgr Functions controller does: a MethodParams error becomes a
// 503, the declared required params are merged with the returned ones, then Handle runs.
func callInFrameworkOrder(ctx context.Context, r *router, method string) *funcapi.FunctionResponse {
	params, err := r.MethodParams(ctx, method)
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
	r := newRouter(testDeps{}, Config{Timeout: time.Second})
	for _, method := range []string{topQueriesMethodID, runningQueriesMethodID} {
		resp := r.Handle(context.Background(), method, funcapi.ResolvedParams{})
		assert.Equal(t, 503, resp.Status, method)
	}
}
