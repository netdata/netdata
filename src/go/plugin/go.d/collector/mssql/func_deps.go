// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"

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

// Session and metrics connections can move to a new server at different times.
// Keep the probe and all reads that join on session IDs on one connection.
func (d functionDeps) WithSession(ctx context.Context, read func(mssqlfunc.Queryer, mssqlfunc.ServerInfo)) error {
	db := d.collector.sessionDB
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
