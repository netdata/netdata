// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
)

type functionDeps struct{ collector *Collector }

var _ mssqlfunc.Deps = functionDeps{}

func (d functionDeps) DB() mssqlfunc.Queryer {
	if d.collector.functionDB == nil {
		return nil
	}
	return d.collector.functionDB
}

func (d functionDeps) WithSession(ctx context.Context, read func(mssqlfunc.Queryer, mssqlfunc.ServerInfo)) error {
	return withServerConnection(ctx, d.collector.sessionDB, read)
}

func (d functionDeps) WithFunctionConnection(ctx context.Context, read func(mssqlfunc.Queryer, mssqlfunc.ServerInfo)) error {
	return withServerConnection(ctx, d.collector.functionDB, read)
}

// A pool may reconnect to another replica between queries. Probe and
// read through the same connection whenever the result joins server state.
func withServerConnection(ctx context.Context, db *sql.DB, read func(mssqlfunc.Queryer, mssqlfunc.ServerInfo)) error {
	if db == nil {
		return mssqlfunc.ErrNotInitialized
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	info, err := readServerInfo(ctx, conn)
	if err != nil {
		return err
	}
	read(conn, info.forDiagnostics())
	return nil
}

func (d functionDeps) ServerInfo() mssqlfunc.ServerInfo {
	return d.collector.currentServerInfo().forDiagnostics()
}

func (d functionDeps) EnsureServerInfo(ctx context.Context, db mssqlfunc.Queryer) error {
	return d.collector.ensureServerInfo(ctx, db)
}

func mssqlFunctionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.funcRouter
}
