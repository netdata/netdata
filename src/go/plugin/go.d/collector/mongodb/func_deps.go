// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"context"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

// funcDeps gives the Functions of a job its client and database selection.
type funcDeps struct {
	collector *Collector
}

func (d funcDeps) Database(name string) *mongo.Database {
	return d.collector.conn.database(name)
}

func (d funcDeps) ListDatabaseNames(ctx context.Context) ([]string, error) {
	return d.collector.selectedDatabases(ctx)
}

func (d funcDeps) Debugf(format string, args ...any) {
	d.collector.Debugf(format, args...)
}

func mongoFunctionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.funcRouter
}
