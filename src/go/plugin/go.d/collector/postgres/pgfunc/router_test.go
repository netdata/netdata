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

func TestPgMethods(t *testing.T) {
	methods := Methods()

	require := assert.New(t)
	require.Len(methods, 3)
	require.Equal("top-queries", methods[0].ID)
	require.Equal("Top Queries", methods[0].Name)
	require.NotEmpty(methods[0].RequiredParams)
	require.Equal("running-queries", methods[1].ID)
	require.Equal("Running Queries", methods[1].Name)
	require.Equal("query-plan", methods[2].ID)
	require.Equal("Query Plan", methods[2].Name)

	// Verify at least one default sort option exists
	var sortParam *funcapi.ParamConfig
	for i := range methods[0].RequiredParams {
		if methods[0].RequiredParams[i].ID == "__sort" {
			sortParam = &methods[0].RequiredParams[i]
			break
		}
	}
	require.NotNil(sortParam, "expected __sort required param")
	require.NotEmpty(sortParam.Options)

	hasDefault := false
	for _, opt := range sortParam.Options {
		if opt.Default {
			hasDefault = true
			require.Equal("totalTime", opt.ID) // camelCase for UI
			break
		}
	}
	require.True(hasDefault, "should have a default sort option")
}

// Every sort option of every method has an ID and a label; Top Queries labels share one prefix.
func TestPgMethods_SortOptionsHaveLabels(t *testing.T) {
	methods := Methods()

	for _, method := range methods {
		var sortParam *funcapi.ParamConfig
		for i := range method.RequiredParams {
			if method.RequiredParams[i].ID == "__sort" {
				sortParam = &method.RequiredParams[i]
				break
			}
		}
		if sortParam == nil {
			continue // Some methods may not have sort params
		}
		for _, opt := range sortParam.Options {
			assert.NotEmpty(t, opt.ID, "sort option must have ID")
			assert.NotEmpty(t, opt.Name, "sort option %s must have Name", opt.ID)
			// Top-queries uses "Top queries by X", running-queries uses plain labels
			if method.ID == "top-queries" {
				assert.Contains(t, opt.Name, "Top queries by", "label should have standard prefix for top-queries")
			}
		}
	}
}
