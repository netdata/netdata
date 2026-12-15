// SPDX-License-Identifier: GPL-3.0-or-later

package mongo

import (
	"context"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"

	"go.mongodb.org/mongo-driver/v2/mongo"
)

type funcDeps struct{ c *Collector }

func (d funcDeps) Database(name string) *mongo.Database {
	return d.c.conn.database(name)
}

func (d funcDeps) ListDatabaseNames(ctx context.Context) ([]string, error) {
	return d.c.selectedDatabases(ctx)
}

func (d funcDeps) Debugf(format string, args ...any) {
	d.c.Debugf(format, args...)
}

func mongoFunctionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.handler
}
