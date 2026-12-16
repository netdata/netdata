// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"context"
	"database/sql"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/sql/sqlfunc"
)

type functionDeps struct{ c *Collector }

// Hold the read lock for the Function call so Cleanup can drain active queries.
func (d functionDeps) AcquireDB() (*sql.DB, context.Context, func()) {
	d.c.dbMu.RLock()
	return d.c.db, d.c.dbCtx, d.c.dbMu.RUnlock
}

func (d functionDeps) Warningf(format string, args ...any) {
	d.c.Warningf(format, args...)
}

func sqlInstanceFunctions(job collectorapi.RuntimeJob) []funcapi.FunctionConfig {
	c, ok := job.Collector().(*Collector)
	if !ok || len(c.Functions) == 0 {
		return nil
	}
	return sqlfunc.Methods(job.Name(), c.Functions)
}

func sqlMethodHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.funcTable
}
