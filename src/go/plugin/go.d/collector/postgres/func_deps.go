// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"

	"github.com/jackc/pgx/v5"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
)

type functionDeps struct{ collector *Collector }

var _ pgfunc.Deps = functionDeps{}

// Conn returns a connection for a Function request: see functionConns.conn.
func (d functionDeps) Conn(ctx context.Context) (*sql.Conn, bool, error) {
	return d.collector.functionConns.conn(ctx)
}

// PlanConnAllowed reports whether a Function may open a session of its own: see functionConns.planConnAllowed.
func (d functionDeps) PlanConnAllowed() bool {
	return d.collector.functionConns.planConnAllowed()
}

// PrivateConn returns a connection from the Function pool: see functionConns.privateConn.
func (d functionDeps) PrivateConn(ctx context.Context) (*sql.Conn, error) {
	return d.collector.functionConns.privateConn(ctx)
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
	checkServerOnCatalogPath(cfg)
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return planConn{
		conn: conn.PgConn(),
	}, nil
}
