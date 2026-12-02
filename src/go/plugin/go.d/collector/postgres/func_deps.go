// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
)

type functionDeps struct{ collector *Collector }

var _ pgfunc.Deps = functionDeps{}

// ownPoolRetryInterval is how long Functions share the metrics connection after the server refuses them their own.
// It equals the connection lifetime, so a role limited to one connection adds at most one refused connection to
// the server log per lifetime while Functions are in use.
const ownPoolRetryInterval = connMaxLifetime

// Conn returns a connection from the Functions' own pool. When the server refuses that pool a connection because of
// a connection limit (a monitoring role created with CONNECTION LIMIT 1, or a server at max_connections), Functions
// share the metrics connection for ownPoolRetryInterval: metrics and Functions wait for each other meanwhile, but
// both work. Then Functions try their own pool again, so a temporary refusal does not last for the rest of the job.
func (d functionDeps) Conn(ctx context.Context) (*sql.Conn, error) {
	c := d.collector
	if c.functionDB == nil {
		return nil, pgfunc.ErrNotReady
	}
	conn, err := d.ownConn(ctx)
	if !errors.Is(err, errShareMetricsConn) {
		return conn, err
	}
	db := c.metricsDB.Load()
	if db == nil {
		return nil, pgfunc.ErrNotReady
	}
	return db.Conn(ctx)
}

var errShareMetricsConn = errors.New("functions share the metrics connection")

// ownConn returns a connection from the Function pool, or errShareMetricsConn while the server refuses the pool one
// or the metrics pool holds no session. A Function session is only ever a second one, opened beside the metrics
// session: on a server or role that allows one session, a Function must not take it while metrics reconnect.
// Requests take their turn one at a time, as the pool's single connection makes them wait anyway, so the requests
// that waited for a refused connection share the metrics one instead of each being refused again.
func (d functionDeps) ownConn(ctx context.Context) (*sql.Conn, error) {
	c := d.collector
	select {
	case c.functionConnTurn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.functionConnTurn }()

	now := time.Now()
	if now.Before(c.functionsShareMetricsUntil) {
		return nil, errShareMetricsConn
	}
	if metrics := c.metricsDB.Load(); metrics != nil && metrics.Stats().OpenConnections == 0 {
		return nil, errShareMetricsConn
	}
	conn, err := c.functionDB.Conn(ctx)
	if !connectionLimitReached(err) {
		return conn, err
	}
	if c.functionsShareMetricsUntil.IsZero() {
		c.Warningf("Functions share the metrics connection: the server refused them their own (%v); "+
			"they try their own again every %s", err, ownPoolRetryInterval)
	} else {
		c.Debugf("Functions share the metrics connection for %s: the server refused them their own (%v)",
			ownPoolRetryInterval, err)
	}
	c.functionsShareMetricsUntil = now.Add(ownPoolRetryInterval)
	return nil, errShareMetricsConn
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
