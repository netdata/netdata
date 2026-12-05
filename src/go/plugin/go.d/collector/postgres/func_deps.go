// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
)

type functionDeps struct{ collector *Collector }

var _ pgfunc.Deps = functionDeps{}

// Conn returns a connection from the Functions' own pool. When the server refuses a connection to the DSN database
// because of a connection limit (a monitoring role created with CONNECTION LIMIT 1, or a server at max_connections),
// Functions share the metrics connection for refusedConnRetryInterval: metrics and Functions wait for each other
// meanwhile, but both work. Then Functions try their own pool again, so a temporary refusal does not last for the
// rest of the job.
func (d functionDeps) Conn(ctx context.Context) (*sql.Conn, bool, error) {
	conn, err := d.PrivateConn(ctx)
	if !errors.Is(err, pgfunc.ErrMetricsReserved) {
		return conn, false, err
	}
	db := d.collector.metricsDB.Load()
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

// PrivateConn returns a connection from the Function pool, or pgfunc.ErrMetricsReserved while Functions share the metrics
// connection or the metrics pool holds no session. A Function session is only ever a second one, opened beside the
// metrics session: on a server or role that allows one session, a Function must not take it while metrics reconnect.
// Requests take their turn one at a time, as the pool's single connection makes them wait anyway, so the requests
// that waited for a refused connection share the metrics one instead of each being refused again. A request that
// waited for the session another request held checks again: sharing may have started meanwhile.
func (d functionDeps) PrivateConn(ctx context.Context) (*sql.Conn, error) {
	c := d.collector
	if c.functionDB == nil {
		return nil, pgfunc.ErrNotReady
	}
	select {
	case c.functionConnTurn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.functionConnTurn }()

	if c.functionsShareMetricsConn() {
		return nil, pgfunc.ErrMetricsReserved
	}
	conn, err := c.functionDB.Conn(ctx)
	if connectionLimitReached(err) {
		return nil, pgfunc.ErrMetricsReserved // the pool's connector started the shared period
	}
	if err == nil && c.functionsShareMetricsConn() {
		_ = conn.Close() // the pool keeps no idle session, so this frees the slot for metrics
		return nil, pgfunc.ErrMetricsReserved
	}
	return conn, err
}

func functionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.funcRouter
}

// ConnectDatabase opens a connection of its own for one Function request, to the named database with the job's DSN
// and authentication. It never shares a connection with metric collection.
func (d functionDeps) ConnectDatabase(ctx context.Context, database string) (pgfunc.PlanConn, error) {
	c := d.collector
	cfg, err := targetDatabaseConfig(c.DSN, database)
	if err != nil {
		return nil, err
	}
	if c.CloudAuth.IsEnabled() {
		if err := c.azureADBeforeConnect(ctx, cfg); err != nil {
			return nil, err
		}
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return planConn{
		conn: conn.PgConn(),
	}, nil
}
