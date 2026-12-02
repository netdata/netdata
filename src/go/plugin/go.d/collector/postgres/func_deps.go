// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
)

type functionDeps struct{ collector *Collector }

var _ pgfunc.Deps = functionDeps{}

func (d functionDeps) DB() pgfunc.Queryer {
	if d.collector.functionDB == nil {
		return nil
	}
	return d.collector.functionDB
}

func pgFunctionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.funcRouter
}
