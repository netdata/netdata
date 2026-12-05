// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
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

func TestPlanCapture_PrivateConnectionRefused(t *testing.T) {
	ctx := t.Context()
	c := New()
	c.Functions.QueryPlan.History = true
	var attempts, sessions atomic.Int32
	c.functionDB = c.newDSNPool(refusedConnector{attempts: &attempts})
	c.db = c.newDSNPool(acceptingConnector{sessions: &sessions})
	c.metricsDB.Store(c.db)
	t.Cleanup(func() { c.Cleanup(context.Background()) })

	metrics, err := c.db.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = metrics.Close() }()

	router := pgfunc.NewRouter(functionDeps{collector: c}, pgfunc.Config{
		Functions: c.Functions,
		Timeout:   75 * time.Millisecond,
	})
	round, err := router.NewPlanCapture().Round(ctx, time.Now(), []pgfunc.CaptureStatement{
		{DatabaseOID: 1, RoleOID: 2, QueryID: 3},
	}, func(ev pgfunc.PlanEvent) error {
		t.Errorf("reserved round wrote an event %+v", ev)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, "the metrics connection is reserved", round.Skipped)
	assert.EqualValues(t, 1, attempts.Load())
	assert.Zero(t, c.db.Stats().WaitCount, "capture must not queue for the metrics session")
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
	c.functionDB = c.newDSNPool(refusedConnector{attempts: &attempts})
	c.functionDB.SetMaxIdleConns(0) // as Init configures the Function pool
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
	assert.WithinDuration(t, time.Now().Add(refusedConnRetryInterval), time.Unix(0, c.functionsShareMetricsUntil.Load()),
		time.Minute, "sharing ends")

	// The retry interval passes: Functions try their own pool again, and share again when it is still refused.
	c.functionsShareMetricsUntil.Store(time.Now().Add(-time.Second).UnixNano())
	runningQueries()
	assert.EqualValues(t, 2, attempts.Load(), "Functions try their own pool again after the retry interval")
	assert.Greater(t, c.functionsShareMetricsUntil.Load(), time.Now().UnixNano())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPostgresFunctions_ConcurrentRequestsShareAfterOneRefusal(t *testing.T) {
	ctx := context.Background()
	c := New()
	c.DSN = "postgres://netdata@127.0.0.1:0/postgres"
	require.NoError(t, c.Init(ctx))
	defer c.Cleanup(ctx)

	// Refusing takes a while, as on a real server, so the requests arrive while the first connection is refused.
	var attempts atomic.Int32
	require.NoError(t, c.functionDB.Close())
	c.functionDB = c.newDSNPool(refusedConnector{attempts: &attempts, delay: 50 * time.Millisecond})
	c.functionDB.SetMaxIdleConns(0) // as Init configures the Function pool
	metrics, _, err := sqlmock.New()
	require.NoError(t, err)
	c.db = metrics
	c.metricsDB.Store(metrics)

	const requests = 4
	errs := make(chan error, requests)
	var wg sync.WaitGroup
	for range requests {
		wg.Go(func() {
			conn, _, err := functionDeps{collector: c}.Conn(ctx)
			if err == nil {
				err = conn.Close()
			}
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		assert.NoError(t, err)
	}
	assert.EqualValues(t, 1, attempts.Load(), "requests waiting for the refused connection share the metrics one")
}

func TestPostgresFunctions_UseMetricsPoolWhileItHasNoSession(t *testing.T) {
	ctx := context.Background()
	c := New()
	c.DSN = "postgres://netdata@127.0.0.1:0/postgres"
	require.NoError(t, c.Init(ctx))
	defer c.Cleanup(ctx)

	var attempts, metricsSessions atomic.Int32
	require.NoError(t, c.functionDB.Close())
	c.functionDB = c.newDSNPool(refusedConnector{attempts: &attempts})
	c.functionDB.SetMaxIdleConns(0) // as Init configures the Function pool
	// The metrics pool has no session, as after its connection lifetime ended and before metrics reconnect.
	metrics := c.newDSNPool(acceptingConnector{sessions: &metricsSessions})
	c.db = metrics
	c.metricsDB.Store(metrics)

	conn, usingMetrics, err := functionDeps{collector: c}.Conn(ctx)
	require.NoError(t, err)
	assert.True(t, usingMetrics)
	require.NoError(t, conn.Close())
	assert.Zero(t, attempts.Load(), "a Function does not open a session of its own before the metrics one")
	assert.EqualValues(t, 1, metricsSessions.Load(), "the Function opens the metrics session, which metrics reuse")
	assert.Zero(t, c.functionsShareMetricsUntil.Load(), "no refusal is recorded")
}

func TestPostgresFunctions_ShareAfterMetricsRefused(t *testing.T) {
	ctx := context.Background()
	c := New()
	c.DSN = "postgres://netdata@127.0.0.1:0/postgres"
	require.NoError(t, c.Init(ctx))
	defer c.Cleanup(ctx)

	var functionAttempts, metricsAttempts, metricsSessions atomic.Int32
	require.NoError(t, c.functionDB.Close())
	c.functionDB = c.newDSNPool(refusedConnector{attempts: &functionAttempts})
	c.functionDB.SetMaxIdleConns(0) // as Init configures the Function pool

	// The server refuses metrics a connection, as when a Function holds the only slot while metrics reconnect.
	refused := c.newDSNPool(refusedConnector{attempts: &metricsAttempts})
	defer func() { _ = refused.Close() }()
	assert.True(t, connectionLimitReached(refused.PingContext(ctx)))
	assert.Greater(t, c.functionsShareMetricsUntil.Load(), time.Now().UnixNano(), "a metrics refusal starts sharing")

	// Metrics reconnect; the next Function request shares their session instead of taking the slot again.
	metrics := c.newDSNPool(acceptingConnector{sessions: &metricsSessions})
	c.db = metrics
	c.metricsDB.Store(metrics)
	require.NoError(t, metrics.PingContext(ctx))

	conn, usingMetrics, err := functionDeps{collector: c}.Conn(ctx)
	require.NoError(t, err)
	assert.True(t, usingMetrics)
	require.NoError(t, conn.Close())
	assert.Zero(t, functionAttempts.Load(), "Functions do not open their own session while sharing")
	assert.EqualValues(t, 1, metricsSessions.Load(), "the Function uses the metrics session")
}

func TestPostgresFunctions_QueuedRequestSharesAfterRefusal(t *testing.T) {
	ctx := context.Background()
	c := New()
	c.DSN = "postgres://netdata@127.0.0.1:0/postgres"
	require.NoError(t, c.Init(ctx))
	defer c.Cleanup(ctx)

	var functionSessions, metricsSessions atomic.Int32
	require.NoError(t, c.functionDB.Close())
	c.functionDB = c.newDSNPool(acceptingConnector{sessions: &functionSessions})
	c.functionDB.SetMaxIdleConns(0) // as Init configures the Function pool
	metrics := c.newDSNPool(acceptingConnector{sessions: &metricsSessions})
	c.db = metrics
	c.metricsDB.Store(metrics)
	require.NoError(t, metrics.PingContext(ctx)) // metrics hold their session

	// One request holds the Function session; the next one waits for it.
	held, usingMetrics, err := functionDeps{collector: c}.Conn(ctx)
	require.NoError(t, err)
	assert.False(t, usingMetrics)
	queued := make(chan *sql.Conn, 1)
	go func() {
		conn, usingMetrics, err := functionDeps{collector: c}.Conn(ctx)
		assert.NoError(t, err)
		assert.True(t, usingMetrics)
		queued <- conn
	}()
	require.Eventually(t, func() bool { return c.functionDB.Stats().WaitCount > 0 },
		5*time.Second, time.Millisecond, "the second request waits for the Function session")

	// Meanwhile the server refuses metrics a connection, and the first request ends.
	c.shareMetricsConnAfterRefusal(&pgconn.PgError{Code: sqlStateTooManyConnections})
	require.NoError(t, held.Close())

	conn := <-queued
	require.NotNil(t, conn)
	defer func() { _ = conn.Close() }()
	assert.Zero(t, c.functionDB.Stats().OpenConnections, "the queued request frees the Function session for metrics")
	assert.Equal(t, 1, metrics.Stats().InUse, "the queued request uses the metrics session")
	assert.EqualValues(t, 1, functionSessions.Load())
	assert.EqualValues(t, 1, metricsSessions.Load())
}

// acceptingConnector is a server that accepts every connection.
type acceptingConnector struct{ sessions *atomic.Int32 }

func (c acceptingConnector) Connect(context.Context) (driver.Conn, error) {
	c.sessions.Add(1)
	return idleSession{}, nil
}

func (acceptingConnector) Driver() driver.Driver { return stdlib.GetDefaultDriver() }

// idleSession is a server session that runs no statements.
type idleSession struct{}

func (idleSession) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (idleSession) Close() error                        { return nil }
func (idleSession) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }

// refusedConnector is a server that refuses every connection because the role reached its connection limit.
type refusedConnector struct {
	attempts *atomic.Int32
	delay    time.Duration
}

func (c refusedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c.attempts.Add(1)
	select {
	case <-time.After(c.delay):
	case <-ctx.Done():
	}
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
