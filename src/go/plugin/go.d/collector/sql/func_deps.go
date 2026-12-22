// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"context"
	"database/sql"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/sql/sqlfunc"
)

type functionDeps struct{ collector *Collector }

var _ sqlfunc.Deps = functionDeps{}

// AcquireDB holds the read lock until release, so Cleanup waits for running Functions.
func (d functionDeps) AcquireDB() (db *sql.DB, shutdown context.Context, release func()) {
	d.collector.dbMu.RLock()
	return d.collector.db, d.collector.funcCtx, d.collector.dbMu.RUnlock
}

func (d functionDeps) Warningf(format string, args ...any) {
	d.collector.Warningf(format, args...)
}

func instanceFunctions(job collectorapi.RuntimeJob) []funcapi.FunctionConfig {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return sqlfunc.Methods(job.Name(), c.Functions)
}

func functionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.funcHandler
}
