// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
)

type functionDeps struct{ collector *Collector }

var _ pgfunc.Deps = functionDeps{}

// refusedConnRetryInterval is how long the collector waits before it opens a connection of the same kind again after
// the server refused one because of a connection limit: Functions share the metrics connection meanwhile, and a
// refused per-database connection waits. It equals the connection lifetime, so on a role limited to one connection
// the Functions try their own connection once per lifetime while they are in use.
const refusedConnRetryInterval = connMaxLifetime

// Conn returns a connection from the Functions' own pool. When the server refuses a connection to the DSN database
// because of a connection limit (a monitoring role created with CONNECTION LIMIT 1, or a server at max_connections),
// Functions share the metrics connection for refusedConnRetryInterval: metrics and Functions wait for each other
// meanwhile, but both work. Then Functions try their own pool again, so a temporary refusal does not last for the
// rest of the job.
func (d functionDeps) Conn(ctx context.Context) (*sql.Conn, bool, error) {
	c := d.collector
	if c.functionDB == nil {
		return nil, false, pgfunc.ErrNotReady
	}
	conn, err := d.ownConn(ctx)
	if !errors.Is(err, errShareMetricsConn) {
		return conn, false, err
	}
	db := c.metricsDB.Load()
	if db == nil {
		return nil, false, pgfunc.ErrNotReady
	}
	conn, err = db.Conn(ctx)
	return conn, err == nil, err
}

func (d functionDeps) PlanConnAllowed() bool {
	c := d.collector
	return c.metricsDB.Load() != nil && !c.functionsShareMetricsConn()
}

var errShareMetricsConn = errors.New("functions share the metrics connection")

// ownConn returns a connection from the Function pool, or errShareMetricsConn while Functions share the metrics
// connection or the metrics pool holds no session. A Function session is only ever a second one, opened beside the
// metrics session: on a server or role that allows one session, a Function must not take it while metrics reconnect.
// Requests take their turn one at a time, as the pool's single connection makes them wait anyway, so the requests
// that waited for a refused connection share the metrics one instead of each being refused again. A request that
// waited for the session another request held checks again: sharing may have started meanwhile.
func (d functionDeps) ownConn(ctx context.Context) (*sql.Conn, error) {
	c := d.collector
	select {
	case c.functionConnTurn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.functionConnTurn }()

	if c.functionsShareMetricsConn() {
		return nil, errShareMetricsConn
	}
	conn, err := c.functionDB.Conn(ctx)
	if connectionLimitReached(err) {
		return nil, errShareMetricsConn // the pool's connector started the shared period
	}
	if err == nil && c.functionsShareMetricsConn() {
		_ = conn.Close() // the pool keeps no idle session, so this frees the slot for metrics
		return nil, errShareMetricsConn
	}
	return conn, err
}

// functionsShareMetricsConn reports whether a Function must use the metrics connection: during the shared period
// after a refusal, or while the metrics pool holds no session.
func (c *Collector) functionsShareMetricsConn() bool {
	if time.Now().UnixNano() < c.functionsShareMetricsUntil.Load() {
		return true
	}
	metrics := c.metricsDB.Load()
	return metrics != nil && metrics.Stats().OpenConnections == 0
}

// shareMetricsConnAfterRefusal makes Functions share the metrics connection for refusedConnRetryInterval after the
// server refused a metrics or Function connection because of a connection limit. The pool counts a session the server
// has already closed, so a Function can still take the only slot while metrics reconnect; the refusal metrics then
// get keeps Functions off their own pool, which bounds such failures to one per interval.
func (c *Collector) shareMetricsConnAfterRefusal(err error) {
	until := time.Now().Add(refusedConnRetryInterval).UnixNano()
	if c.functionsShareMetricsUntil.Swap(until) == 0 {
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

func pgFunctionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.funcRouter
}
