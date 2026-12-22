// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

import (
	"context"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/rethinkdb/rethinkdbfunc"
)

type funcDeps struct {
	collector *Collector
}

func (d funcDeps) Jobs(ctx context.Context) ([]map[string]any, error) {
	c := d.collector
	c.rdbMu.Lock()
	conn := c.rdb
	c.rdbMu.Unlock()
	if conn == nil {
		return nil, rethinkdbfunc.ErrNotReady
	}
	return conn.jobs(ctx)
}

func rethinkdbFunctionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.handler
}
