// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMSSQLFunctions_TimeoutAndCancellation(t *testing.T) {
	// The request reaches a handler only as a cancellation: the only deadline a handler sees is the Function timeout.
	for _, method := range []string{
		"top-queries",
		"query-history",
		"plan-history",
		"running-queries",
		"deadlock-info",
		"error-info",
	} {
		t.Run(method, func(t *testing.T) {
			option := strings.ReplaceAll(method, "-", "_")
			for name, tc := range map[string]struct {
				functionTimeout time.Duration
				cancelRequest   bool
				wantStatus      int
				wantMessage     string // <option> stands for the method's functions.<option> config key
			}{
				"metrics timeout does not expire the function": {
					wantStatus:  500,
					wantMessage: "failed to detect SQL engine edition: probe completed",
				},
				"explicit function timeout": {
					functionTimeout: time.Millisecond,
					wantStatus:      504,
					wantMessage:     "<option> query timed out: the Function timeout is 1ms (functions.<option>.timeout)",
				},
				"request cancellation": {
					cancelRequest: true,
					wantStatus:    499,
					wantMessage:   "query canceled",
				},
			} {
				t.Run(name, func(t *testing.T) {
					// The fake clock moves only while the query waits, so on any machine the query starts
					// and the 1ms timeout comes before the 20ms reply.
					synctest.Test(t, func(t *testing.T) {
						db, mock, err := sqlmock.New()
						require.NoError(t, err)
						defer db.Close()
						c := New()
						c.functionDB = db
						c.sessionDB = db
						c.Timeout = confopt.Duration(time.Millisecond)
						c.Functions.TopQueries.Timeout = confopt.Duration(tc.functionTimeout)
						c.Functions.QueryHistory.Timeout = confopt.Duration(tc.functionTimeout)
						c.Functions.PlanHistory.Timeout = confopt.Duration(tc.functionTimeout)
						c.Functions.RunningQueries.Timeout = confopt.Duration(tc.functionTimeout)
						c.Functions.DeadlockInfo.Timeout = confopt.Duration(tc.functionTimeout)
						c.Functions.ErrorInfo.Timeout = confopt.Duration(tc.functionTimeout)
						ctx, cancel := context.WithCancel(context.Background())
						defer cancel()
						if tc.cancelRequest {
							cancel()
						} else {
							mock.ExpectQuery("SERVERPROPERTY").WillDelayFor(20 * time.Millisecond).
								WillReturnError(errors.New("probe completed"))
						}
						handler := mssqlfunc.NewRouter(functionDeps{
							collector: c,
						}, c.Logger, c.Functions)
						response := callFunction(ctx, handler, method)
						assert.Equal(t, tc.wantStatus, response.Status, response.Message)
						assert.Equal(t, strings.ReplaceAll(tc.wantMessage, "<option>", option), response.Message)
						assert.Zero(t, db.Stats().InUse)
						require.NoError(t, mock.ExpectationsWereMet())
					})
				})
			}
		})
	}
}

// callFunction passes a request without parameters to a Function the way the framework does.
func callFunction(ctx context.Context, handler funcapi.MethodHandler, method string) *funcapi.FunctionResponse {
	if method == "query-history" || method == "plan-history" || method == "deadlock-info" {
		return handler.(funcapi.RawMethodHandler).HandleRaw(ctx, funcapi.RawMethodRequest{
			Method: method,
		})
	}
	return handler.Handle(ctx, method, funcapi.ResolvedParams{})
}

func TestErrorInfoFunctionTimeoutOverridesCollectorTimeout(t *testing.T) {
	// On the fake clock only the two replies take time, so a slow machine cannot use up the Function timeout.
	synctest.Test(t, func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
		require.NoError(t, err)
		defer db.Close()

		mock.ExpectQuery("server_event_session_fields").
			WillDelayFor(20 * time.Millisecond).
			WillReturnRows(sqlmock.NewRows([]string{"file_path"}).AddRow(`C:\Logs\nd_err.xel`))
		mock.ExpectQuery("fn_xe_file_target_read_file").
			WillDelayFor(20 * time.Millisecond).
			WillReturnRows(sqlmock.NewRows([]string{
				"event_time", "error_number", "error_state", "message", "sql_text", "query_hash",
			}))

		c := New()
		c.functionDB = db
		c.Timeout = confopt.Duration(5 * time.Millisecond)
		c.Functions.ErrorInfo.Timeout = confopt.Duration(200 * time.Millisecond)
		c.serverInfo.Store(&serverInfo{
			version:       "16.0.4265.3",
			majorVersion:  16,
			engineEdition: 3,
		})
		handler := mssqlfunc.NewRouter(functionDeps{
			collector: c,
		}, c.Logger, c.Functions)

		response := handler.Handle(context.Background(), "error-info", nil)
		assert.Equal(t, 200, response.Status)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}
