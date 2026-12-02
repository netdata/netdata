// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
)

type functionDeps struct{ collector *Collector }

var _ pgfunc.Deps = functionDeps{}

// Conn returns a connection from the Functions' own pool. When the server refuses that pool a connection because of
// a connection limit (a monitoring role created with CONNECTION LIMIT 1, for example), Functions share the metrics
// connection for the rest of the job: metrics and Functions wait for each other again, but both work. The switch is
// not undone, so the server does not log a refused connection on every request.
func (d functionDeps) Conn(ctx context.Context) (*sql.Conn, error) {
	c := d.collector
	if c.functionDB == nil {
		return nil, pgfunc.ErrNotReady
	}
	if !c.functionsShareMetricsDB.Load() {
		conn, err := c.functionDB.Conn(ctx)
		if !connectionLimitReached(err) {
			return conn, err
		}
		if c.functionsShareMetricsDB.CompareAndSwap(false, true) {
			c.Warningf("Functions share the metrics connection from now on: the server refused them their own (%v)", err)
		}
	}
	db := c.metricsDB.Load()
	if db == nil {
		return nil, pgfunc.ErrNotReady
	}
	return db.Conn(ctx)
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
