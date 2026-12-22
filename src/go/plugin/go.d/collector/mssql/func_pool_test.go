// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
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
				response := c.funcRouter.Handle(ctx, method, funcapi.ResolvedParams{})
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
		response := c.funcRouter.Handle(context.Background(), method, funcapi.ResolvedParams{})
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
	assert.Empty(t, history, "Query History must still wait")

	cancel()
	assert.Equal(t, 499, (<-history).Status)
	require.NoError(t, sessionsMock.ExpectationsWereMet())
	require.NoError(t, functionsMock.ExpectationsWereMet())
}

func TestMSSQLFunctions_BeforeInit(t *testing.T) {
	c := New()
	r := mssqlfunc.NewRouter(functionDeps{
		collector: c,
	}, c.Logger, c.Functions)
	for _, method := range []string{"top-queries", "deadlock-info", "error-info", "running-queries"} {
		response := r.Handle(context.Background(), method, funcapi.ResolvedParams{})
		assert.Equal(t, 503, response.Status)
	}
	assert.Nil(t, c.db)
	assert.Nil(t, c.functionDB)
	assert.Nil(t, c.sessionDB)
	c.Cleanup(context.Background())
}
