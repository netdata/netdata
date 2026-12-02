// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var functionMethods = []string{"top-queries", "running-queries"}

func TestCollector_FunctionPoolLifecycle(t *testing.T) {
	ctx := context.Background()
	c := New()
	// A valid DSN without a listening database proves Init does no network I/O.
	c.DSN = "postgres://netdata@127.0.0.1:0/postgres"
	require.NoError(t, c.Init(ctx))
	defer c.Cleanup(ctx)
	require.NotNil(t, c.functionDB)
	assert.Nil(t, c.db)
	assert.Equal(t, 1, c.functionDB.Stats().MaxOpenConnections)
	assert.Zero(t, c.functionDB.Stats().OpenConnections)

	// Partial initialization: Functions have a pool, but metrics never connected.
	db := c.functionDB
	c.Cleanup(ctx)
	c.Cleanup(ctx)
	assert.Same(t, db, c.functionDB)
	assert.ErrorContains(t, db.PingContext(ctx), "database is closed")
	for _, method := range functionMethods {
		response := c.funcRouter.Handle(ctx, method, funcapi.ResolvedParams{})
		assert.Equal(t, 500, response.Status, "%s: %s", method, response.Message)
		assert.Contains(t, response.Message, "database is closed", method)
	}
	assert.Zero(t, db.Stats().OpenConnections, "requests after cleanup must not reopen a pool")
}

func TestPostgresFunctions_CanceledBeforeFirstConnection(t *testing.T) {
	for _, method := range functionMethods {
		t.Run(method, func(t *testing.T) {
			c := New()
			c.DSN = "postgres://netdata@127.0.0.1:0/postgres"
			require.NoError(t, c.Init(context.Background()))
			defer c.Cleanup(context.Background())

			canceled, cancel := context.WithCancel(context.Background())
			cancel()
			expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancelExpired()

			for ctx, wantStatus := range map[context.Context]int{canceled: 499, expired: 504} {
				response := c.funcRouter.Handle(ctx, method, funcapi.ResolvedParams{})
				assert.Equal(t, wantStatus, response.Status, response.Message)
			}
			assert.Zero(t, c.functionDB.Stats().OpenConnections)
			assert.Nil(t, c.db)
		})
	}
}

func TestCollector_CleanupClosesBothPools(t *testing.T) {
	c := New()
	metrics, metricsMock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = metrics.Close() }()
	functions, functionsMock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = functions.Close() }()
	c.db = metrics
	c.functionDB = functions
	metricsMock.ExpectClose()
	functionsMock.ExpectClose()

	c.Cleanup(context.Background())
	c.Cleanup(context.Background())

	assert.Nil(t, c.db)
	assert.Same(t, functions, c.functionDB)
	require.NoError(t, metricsMock.ExpectationsWereMet())
	require.NoError(t, functionsMock.ExpectationsWereMet())
}

func TestPostgresFunctions_ShareMetricsConnectionWhenRefused(t *testing.T) {
	ctx := context.Background()
	c := New()
	c.DSN = "postgres://netdata@127.0.0.1:0/postgres"
	require.NoError(t, c.Init(ctx))
	defer c.Cleanup(ctx)

	// The server refuses the Function pool a connection, as for a role created with CONNECTION LIMIT 1.
	var attempts atomic.Int32
	require.NoError(t, c.functionDB.Close())
	c.functionDB = sql.OpenDB(refusedConnector{attempts: &attempts})
	metrics, mock, err := sqlmock.New()
	require.NoError(t, err)
	c.db = metrics
	c.metricsDB.Store(metrics) // as collect does when it connects

	mock.ExpectQuery(`SHOW server_version_num`).WillReturnRows(sqlmock.NewRows([]string{"server_version_num"}).AddRow("170002"))
	for range 3 {
		mock.ExpectQuery(`pg_stat_activity`).WillReturnRows(sqlmock.NewRows([]string{"pid"}))
	}
	runningQueries := func() {
		t.Helper()
		resp := c.funcRouter.Handle(ctx, "running-queries", funcapi.ResolvedParams{})
		assert.Equal(t, 200, resp.Status, resp.Message)
	}

	runningQueries()
	runningQueries()
	assert.EqualValues(t, 1, attempts.Load(), "a refused Function connection is not attempted again at once")
	sharedUntil := time.Unix(0, c.functionsShareMetricsUntil.Load())
	assert.WithinDuration(t, time.Now().Add(ownPoolRetryInterval), sharedUntil, time.Minute, "sharing ends")

	// The retry interval passes: Functions try their own pool again, and share again when it is still refused.
	c.functionsShareMetricsUntil.Store(time.Now().Add(-time.Second).UnixNano())
	runningQueries()
	assert.EqualValues(t, 2, attempts.Load(), "Functions try their own pool again after the retry interval")
	assert.Greater(t, c.functionsShareMetricsUntil.Load(), time.Now().UnixNano())
	require.NoError(t, mock.ExpectationsWereMet())
}

// refusedConnector is a server that refuses every connection because the role reached its connection limit.
type refusedConnector struct{ attempts *atomic.Int32 }

func (c refusedConnector) Connect(context.Context) (driver.Conn, error) {
	c.attempts.Add(1)
	return nil, &pgconn.PgError{Severity: "FATAL", Code: "53300", Message: `too many connections for role "netdata"`}
}

func (refusedConnector) Driver() driver.Driver { return stdlib.GetDefaultDriver() }

func TestPostgresFunctions_BeforeInit(t *testing.T) {
	c := New()
	r := pgfunc.NewRouter(functionDeps{collector: c}, pgfunc.Config{})
	for _, method := range functionMethods {
		response := r.Handle(context.Background(), method, funcapi.ResolvedParams{})
		assert.Equal(t, 503, response.Status, "%s: %s", method, response.Message)
	}
	assert.Nil(t, c.db)
	assert.Nil(t, c.functionDB)
	c.Cleanup(context.Background())
}
