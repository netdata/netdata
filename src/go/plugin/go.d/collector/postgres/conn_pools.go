// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
)

// refusedConnRetryInterval is how long the collector waits before it opens a connection of the same kind again after
// the server refused one because of a connection limit: Functions share the metrics connection meanwhile, and a
// refused per-database connection waits. It equals the connection lifetime, so on a role limited to one connection
// the Functions try their own connection once per lifetime while they are in use.
const refusedConnRetryInterval = connMaxLifetime

// functionConns owns how Function requests connect to the DSN database. A Function session is only ever a second
// session, opened beside the metrics one: on a server or role that allows one session, a Function must not take it
// while metrics reconnect. So while the server refuses a connection because of a connection limit, and while the
// metrics pool holds no session, Functions share the metrics pool instead of their own.
//
// The collection goroutine publishes the metrics pool and can start a shared period from a reconnect inside a metric
// query; Function requests and the plan capture loop read both from their own goroutines.
type functionConns struct {
	// pool serves Functions. Init sets it and no request replaces it; it keeps no idle connection, so one side
	// holding its single connection cannot stall the other, and Cleanup closes it but keeps the handle.
	pool *sql.DB
	// metrics publishes the metrics pool to Function requests once collection has opened it.
	metrics atomic.Pointer[sql.DB]
	// turn admits one Function request at a time to take a connection.
	turn chan struct{}
	// sharedUntil ends the period (Unix nanoseconds) in which Functions share the metrics pool after a refusal.
	sharedUntil atomic.Int64
}

// setPool installs the Function pool. A Function holds a server session only while its request runs, so on a server
// or role with few sessions it cannot keep one that metrics need. Function requests are rare (the UI refreshes them
// every 10 seconds).
func (f *functionConns) setPool(db *sql.DB) {
	db.SetMaxIdleConns(0)
	f.pool = db
}

// close closes the Function pool and keeps the handle, so an in-flight request fails with a closed-database error
// instead of a nil dereference; sql.DB.Close tolerates a repeated Cleanup.
func (f *functionConns) close() error {
	if f.pool == nil {
		return nil
	}
	return f.pool.Close()
}

// sharingMetrics reports whether a Function must use the metrics connection: during the shared period after a
// refusal, or while the metrics pool holds no session.
func (f *functionConns) sharingMetrics() bool {
	if time.Now().UnixNano() < f.sharedUntil.Load() {
		return true
	}
	metrics := f.metrics.Load()
	return metrics != nil && metrics.Stats().OpenConnections == 0
}

// startSharing starts or extends a shared period of refusedConnRetryInterval and reports whether it is the job's
// first. The pool counts a session the server has already closed, so a Function can still take the only slot while
// metrics reconnect; the refusal metrics then get keeps Functions off their own pool, which bounds such failures to
// one per interval.
func (f *functionConns) startSharing() (first bool) {
	until := time.Now().Add(refusedConnRetryInterval).UnixNano()
	return f.sharedUntil.Swap(until) == 0
}

// conn returns a connection from the Functions' own pool, or from the metrics pool while Functions share it; shared
// reports the latter. When the server refuses a connection to the DSN database because of a connection limit (a
// monitoring role created with CONNECTION LIMIT 1, or a server at max_connections), Functions share the metrics
// connection for refusedConnRetryInterval: metrics and Functions wait for each other meanwhile, but both work. Then
// Functions try their own pool again, so a temporary refusal does not last for the rest of the job.
func (f *functionConns) conn(ctx context.Context) (conn *sql.Conn, shared bool, err error) {
	conn, err = f.privateConn(ctx)
	if !errors.Is(err, pgfunc.ErrMetricsReserved) {
		return conn, false, err
	}
	db := f.metrics.Load()
	if db == nil {
		return nil, false, pgfunc.ErrNotReady
	}
	conn, err = db.Conn(ctx)
	return conn, err == nil, err
}

// planConnAllowed reports whether a Function may open a session of its own: metrics hold theirs and Functions do not
// share it.
func (f *functionConns) planConnAllowed() bool {
	return f.metrics.Load() != nil && !f.sharingMetrics()
}

// privateConn returns a connection from the Function pool, or pgfunc.ErrMetricsReserved while Functions share the
// metrics connection or the metrics pool holds no session. Requests take their turn one at a time, as the pool's single
// connection makes them wait anyway, so the requests that waited for a refused connection share the metrics one
// instead of each being refused again. A request that waited for the session another request held checks again:
// sharing may have started meanwhile.
func (f *functionConns) privateConn(ctx context.Context) (*sql.Conn, error) {
	if f.pool == nil {
		return nil, pgfunc.ErrNotReady
	}
	select {
	case f.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-f.turn }()

	if f.sharingMetrics() {
		return nil, pgfunc.ErrMetricsReserved
	}
	conn, err := f.pool.Conn(ctx)
	if connectionLimitReached(err) {
		return nil, pgfunc.ErrMetricsReserved // the pool's connector started the shared period
	}
	if err == nil && f.sharingMetrics() {
		_ = conn.Close() // the pool keeps no idle session, so this frees the slot for metrics
		return nil, pgfunc.ErrMetricsReserved
	}
	return conn, err
}

// shareMetricsConnAfterRefusal makes Functions share the metrics connection for refusedConnRetryInterval after the
// server refused a metrics or Function connection because of a connection limit.
func (c *Collector) shareMetricsConnAfterRefusal(err error) {
	if c.functionConns.startSharing() {
		c.Warningf("Functions share the metrics connection: the server refused a connection (%v); "+
			"they try their own again every %s", err, refusedConnRetryInterval)
		return
	}
	c.Debugf("Functions share the metrics connection for %s: the server refused a connection (%v)",
		refusedConnRetryInterval, err)
}

// refusalObserver is a connector that reports the connections the server refuses because of a connection limit.
// The metrics and Function pools dial through one, so a refusal is seen wherever it happens, including the reconnects
// database/sql makes inside metric queries. Per-database pools do not: their queries never fail a collection, and a
// limit there can be the database's own, which Function sessions do not count against.
type refusalObserver struct {
	driver.Connector
	refused func(error)
}

func (o refusalObserver) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := o.Connector.Connect(ctx)
	if connectionLimitReached(err) {
		o.refused(err)
	}
	return conn, err
}

// sqlStateTooManyConnections is the SQLSTATE of a connection refused because the role, the database or the server
// reached its connection limit.
const sqlStateTooManyConnections = "53300"

func connectionLimitReached(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == sqlStateTooManyConnections
}
