// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mssqldb "github.com/microsoft/go-mssqldb"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMSSQLFunctions_CanceledBeforeFirstConnection(t *testing.T) {
	for _, method := range []string{"top-queries", "deadlock-info", "error-info", "running-queries"} {
		t.Run(method, func(t *testing.T) {
			c := New()
			c.DSN = "sqlserver://127.0.0.1:0"
			require.NoError(t, c.Init(context.Background()))
			defer c.Cleanup(context.Background())
			for _, deadline := range []bool{false, true} {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				wantStatus := 499
				if deadline {
					ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
					defer cancel()
					wantStatus = 504
				}
				response := callFunction(ctx, c.funcRouter, method)
				assert.Equal(t, wantStatus, response.Status, response.Message)
				assert.Zero(t, c.functionDB.Stats().OpenConnections)
				assert.Zero(t, c.sessionDB.Stats().OpenConnections)
				assert.Nil(t, c.db)
			}
		})
	}
}

func TestCollector_FunctionPoolLifecycle(t *testing.T) {
	c := New()
	// A valid DSN without a listening database proves Init does no network I/O.
	c.DSN = "sqlserver://127.0.0.1:0"
	require.NoError(t, c.Init(context.Background()))
	defer c.Cleanup(context.Background())
	assert.Nil(t, c.db)
	pools := map[string]*sql.DB{
		"functions": c.functionDB,
		"sessions":  c.sessionDB,
	}
	for name, db := range pools {
		require.NotNil(t, db, name)
		assert.Equal(t, 1, db.Stats().MaxOpenConnections, name)
		assert.Zero(t, db.Stats().OpenConnections, name)
	}

	// Partial initialization: Functions have their pools, but metrics never connected.
	c.Cleanup(context.Background())
	c.Cleanup(context.Background())
	assert.Same(t, pools["functions"], c.functionDB)
	assert.Same(t, pools["sessions"], c.sessionDB)
	for name, db := range pools {
		assert.ErrorContains(t, db.PingContext(context.Background()), "database is closed", name)
	}
	for _, method := range []string{"top-queries", "deadlock-info", "error-info", "running-queries"} {
		response := callFunction(context.Background(), c.funcRouter, method)
		assert.Equal(t, 500, response.Status, response.Message)
		assert.Contains(t, response.Message, "database is closed")
	}
	for name, db := range pools {
		assert.Zero(t, db.Stats().OpenConnections, "requests after cleanup must not reopen the pool of %s", name)
	}
}

func TestCollector_CleanupClosesEveryPool(t *testing.T) {
	c := New()
	for _, pool := range []**sql.DB{&c.db, &c.functionDB, &c.sessionDB} {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()
		mock.ExpectClose()
		*pool = db
		defer func() { assert.NoError(t, mock.ExpectationsWereMet()) }()
	}
	c.Cleanup(context.Background())
	c.Cleanup(context.Background())
	assert.Nil(t, c.db)
}

// Query History can run until its timeout. Running Queries has its own connection, for its server
// check too, so it answers while the connection of the other Functions is busy.
func TestMSSQLFunctions_RunningQueriesDoesNotWaitForOtherFunctions(t *testing.T) {
	c := New()
	functions, functionsMock, err := sqlmock.New()
	require.NoError(t, err)
	defer functions.Close()
	functions.SetMaxOpenConns(1)
	sessions, sessionsMock, err := sqlmock.New()
	require.NoError(t, err)
	defer sessions.Close()
	c.functionDB, c.sessionDB = functions, sessions
	handler := mssqlfunc.NewRouter(functionDeps{
		collector: c,
	}, c.Logger, c.Functions)

	busy, err := functions.Conn(t.Context())
	require.NoError(t, err)
	defer busy.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	history := make(chan *funcapi.FunctionResponse, 1)
	go func() { history <- callFunction(ctx, handler, "query-history") }()
	require.Eventually(t, func() bool { return functions.Stats().WaitCount > 0 }, 5*time.Second, time.Millisecond)

	sessionsMock.ExpectQuery("SERVERPROPERTY").
		WillReturnRows(sqlmock.NewRows([]string{"version", "engine_edition"}).AddRow("16.0.1", 3))
	sessionsMock.ExpectQuery("dm_os_waiting_tasks").WillReturnRows(sqlmock.NewRows(nil))
	sessionsMock.ExpectQuery("dm_exec_requests").WillReturnRows(sqlmock.NewRows(nil))
	sessionsMock.ExpectQuery("dm_tran_session_transactions").WillReturnRows(sqlmock.NewRows(nil))
	response := callFunction(t.Context(), handler, "running-queries")
	assert.Equal(t, 200, response.Status, response.Message)
	assert.Zero(t, c.currentServerInfo(), "session properties belong only to this request")
	assert.Empty(t, history, "Query History must still wait")

	cancel()
	assert.Equal(t, 499, (<-history).Status)
	require.NoError(t, sessionsMock.ExpectationsWereMet())
	require.NoError(t, functionsMock.ExpectationsWereMet())
}

func TestMSSQLFunctions_RunningQueriesUsesSessionServer(t *testing.T) {
	tests := map[string]struct {
		metricsVersion string
		sessionVersion string
		edition        int
		zoneSQL        string
		permission     string
	}{
		"metrics moved to 2022 first": {
			metricsVersion: "16.0",
			sessionVersion: "15.0",
			edition:        3,
			zoneSQL:        "DECLARE @zone int",
			permission:     "VIEW SERVER STATE",
		},
		"sessions on 2022 while metrics reads 2019": {
			metricsVersion: "15.0",
			sessionVersion: "16.0",
			edition:        3,
			zoneSQL:        "CURRENT_TIMEZONE_ID",
			permission:     "VIEW SERVER PERFORMANCE STATE",
		},
		"managed instance uses named zones despite its version": {
			metricsVersion: "15.0",
			sessionVersion: "12.0",
			edition:        engineEditionAzureSQLManagedInstance,
			zoneSQL:        "CURRENT_TIMEZONE_ID",
			permission:     "VIEW SERVER STATE",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			metrics, metricsMock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer metrics.Close()
			sessions, sessionsMock, err := sqlmock.New()
			require.NoError(t, err)
			defer sessions.Close()
			sessions.SetMaxOpenConns(1)
			c.db, c.sessionDB = metrics, sessions
			handler := mssqlfunc.NewRouter(functionDeps{
				collector: c,
			}, c.Logger, c.Functions)
			metricsMock.ExpectQuery(querySessions).WillReturnRows(sessionRows().AddRow(serverStart, 15, 26, test.metricsVersion, 3))
			require.NoError(t, runCycle(t, c, t.Context(), c.collectSessions))
			snapshot := c.currentServerInfo()
			require.Equal(t, test.metricsVersion, snapshot.version)

			expectProbe := func() {
				sessionsMock.ExpectQuery("SERVERPROPERTY").
					WillReturnRows(sqlmock.NewRows([]string{"version", "edition"}).AddRow(test.sessionVersion, test.edition))
			}
			expectProbe()
			sessionsMock.ExpectQuery("dm_os_waiting_tasks").WillReturnRows(sqlmock.NewRows(nil))
			sessionsMock.ExpectQuery(test.zoneSQL + ".*dm_exec_requests").WillReturnRows(sqlmock.NewRows(nil))
			sessionsMock.ExpectQuery(test.zoneSQL + ".*dm_tran_session_transactions").WillReturnRows(sqlmock.NewRows(nil))
			response := callFunction(t.Context(), handler, "running-queries")
			require.Equal(t, 200, response.Status, response.Message)
			require.Zero(t, sessions.Stats().InUse)
			assert.Equal(t, snapshot, c.currentServerInfo())

			expectProbe()
			sessionsMock.ExpectQuery("dm_os_waiting_tasks").WillReturnError(errors.New("permission denied"))
			sessionsMock.ExpectQuery("HAS_PERMS_BY_NAME").WithArgs(test.permission).
				WillReturnRows(sqlmock.NewRows([]string{"login", "granted"}).AddRow("monitoring", 0))
			response = callFunction(t.Context(), handler, "running-queries")
			assert.Equal(t, 403, response.Status, response.Message)
			assert.Contains(t, response.Message, "GRANT "+test.permission+" TO")
			assert.Zero(t, sessions.Stats().InUse)
			assert.Equal(t, snapshot, c.currentServerInfo())
			require.NoError(t, metricsMock.ExpectationsWereMet())
			require.NoError(t, sessionsMock.ExpectationsWereMet())
		})
	}
}

func TestMSSQLFunctions_BeforeInit(t *testing.T) {
	c := New()
	r := mssqlfunc.NewRouter(functionDeps{
		collector: c,
	}, c.Logger, c.Functions)
	for _, method := range []string{"top-queries", "deadlock-info", "error-info", "running-queries"} {
		response := callFunction(context.Background(), r, method)
		assert.Equal(t, 503, response.Status)
	}
	assert.Nil(t, c.db)
	assert.Nil(t, c.functionDB)
	assert.Nil(t, c.sessionDB)
	c.Cleanup(context.Background())
}

func TestMSSQLFunctions_DeadlockInfoUsesFunctionServer(t *testing.T) {
	for name, tc := range map[string]struct {
		edition, status int
		message         string
	}{
		"permissions follow the function connection": {3, 403, "GRANT VIEW SERVER STATE"},
		"edition follows the function connection":    {engineEditionAzureSQLDatabase, 503, "Azure SQL Database"},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			db.SetMaxOpenConns(1)
			c := New()
			c.functionDB = db
			c.refreshServerInfo("16.0", 3)
			metrics := c.currentServerInfo()
			mock.ExpectQuery("SERVERPROPERTY").WillReturnRows(sqlmock.NewRows([]string{"version", "edition"}).AddRow("15.0", tc.edition))
			if tc.edition == 3 {
				mock.ExpectQuery("FROM sys.server_event_sessions").WillReturnError(errors.New("permission denied"))
				mock.ExpectQuery("HAS_PERMS_BY_NAME").WithArgs("VIEW SERVER STATE").
					WillReturnRows(sqlmock.NewRows([]string{"login", "granted"}).AddRow("monitoring", 0))
			}
			handler := mssqlfunc.NewRouter(functionDeps{collector: c}, c.Logger, c.Functions)
			resp := callFunction(t.Context(), handler, "deadlock-info")
			assert.Equal(t, tc.status, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.message)
			assert.Equal(t, metrics, c.currentServerInfo())
			assert.Zero(t, db.Stats().InUse)
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestMSSQLFunctions_DeadlockInfoDoesNotReconnectDuringRead(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	c := New()
	c.functionDB = db
	handler := mssqlfunc.NewRouter(functionDeps{collector: c}, c.Logger, c.Functions)
	mock.ExpectQuery("SERVERPROPERTY").WillReturnRows(sqlmock.NewRows([]string{"version", "edition"}).AddRow("16.0", 3))
	mock.ExpectQuery("FROM sys.server_event_sessions").WithArgs("system_health", "xml_deadlock_report").
		WillReturnRows(sqlmock.NewRows(make([]string, 9)).AddRow(time.Now(), 0, "health", true, false, time.Now(), 0, nil, "system_health"))
	mock.ExpectQuery("FROM sys.server_event_sessions").WithArgs("netdata_deadlocks", "xml_deadlock_report").
		WillReturnRows(sqlmock.NewRows(make([]string, 9)))
	mock.ExpectQuery("WHERE f.object_name").WillReturnError(driver.ErrBadConn)
	resp := callFunction(t.Context(), handler, "deadlock-info")
	assert.Equal(t, 500, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, driver.ErrBadConn.Error())
	assert.Zero(t, db.Stats().InUse)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestMSSQLFunctions_PlanHistoryConnections(t *testing.T) {
	change := time.Now().Add(-10 * time.Minute)
	broken := mssqldb.Error{
		Number:  824,
		Class:   24,
		Message: "SQL Server detected a logical consistency-based I/O error",
	}
	for name, tc := range map[string]struct {
		textsError error
		wantStatus int
		wantText   string
	}{
		// The error of the first database ends its connection. The second database must not need that connection.
		"a database that breaks its connection": {
			wantStatus: 200,
			wantText:   "SELECT 1",
		},
		// The query IDs from the first statement for a database mean nothing on another server.
		"no other connection between the statements for a database": {
			textsError: driver.ErrBadConn,
			wantStatus: 500,
			wantText:   driver.ErrBadConn.Error(),
		},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			db.SetMaxOpenConns(1)
			c := New()
			c.functionDB = db
			handler := mssqlfunc.NewRouter(functionDeps{collector: c}, c.Logger, c.Functions)
			// Each connection starts with a look at the server.
			connect := func() {
				mock.ExpectQuery("SERVERPROPERTY").
					WillReturnRows(sqlmock.NewRows([]string{"version", "edition"}).AddRow("16.0", 3))
			}
			connect()
			mock.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
			mock.ExpectQuery("FROM sys.databases").WillReturnRows(
				sqlmock.NewRows([]string{
					"name", "online", "is_reserved", "on_replica", "is_on", "is_closed", "lacks", "login", "has_server_permission",
					"connects_to_any",
				}).
					AddRow("broken", true, false, false, true, false, nil, "monitoring", true, false).
					AddRow("shop", true, false, false, true, false, nil, "monitoring", true, false),
			)
			connect()
			mock.ExpectQuery("query_store_runtime_stats").WillReturnError(broken)
			connect()
			runs := sqlmock.NewRows(make([]string, 13))
			for i, end := range []time.Time{change.Add(-time.Minute), change} {
				runs.AddRow(1, fmt.Sprint("shape ", i), i, 1, end, end, 1, 1, 1, 1.0, 1.0, 1.0, 1.0)
			}
			mock.ExpectQuery("query_store_runtime_stats").WillReturnRows(runs)
			texts := mock.ExpectQuery("query_store_query_text")
			if tc.textsError != nil {
				texts.WillReturnError(tc.textsError)
			} else {
				texts.WillReturnRows(sqlmock.NewRows(make([]string, 5)).AddRow(1, "0xAA", "SELECT 1", "", 1))
			}

			resp := callFunction(t.Context(), handler, "plan-history")

			assert.Equal(t, tc.wantStatus, resp.Status, resp.Message)
			assert.Contains(t, resp.Message+fmt.Sprint(resp.Data), tc.wantText)
			if tc.wantStatus == 200 {
				assert.Contains(t, fmt.Sprint(resp.Data), broken.Message)
			}
			assert.Zero(t, db.Stats().InUse)
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
