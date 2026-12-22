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

func (d functionDeps) DB() mssqlfunc.Queryer        { return functionPool(d.collector.functionDB) }
func (d functionDeps) SessionDB() mssqlfunc.Queryer { return functionPool(d.collector.sessionDB) }

// functionPool returns a nil interface for a pool that does not exist yet.
func functionPool(db *sql.DB) mssqlfunc.Queryer {
	if db == nil {
		return nil
	}
	return db
}

func (d functionDeps) ServerInfo() mssqlfunc.ServerInfo {
	info := d.collector.currentServerInfo()
	return mssqlfunc.ServerInfo{
		MajorVersion:            info.majorVersion,
		AzureSQLDatabase:        info.engineEdition == engineEditionAzureSQLDatabase,
		AzureSQLManagedInstance: info.engineEdition == engineEditionAzureSQLManagedInstance,
	}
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
