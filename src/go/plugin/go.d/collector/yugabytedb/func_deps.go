// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/yugabytedb/yugabytedbfunc"
)

func yugabyteFunctionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.funcRouter
}

type functionDeps struct {
	functions FunctionsConfig
	timeout   time.Duration
}

func (d functionDeps) Connection() (string, time.Duration) {
	timeout := d.timeout
	if timeout <= 0 {
		timeout = time.Second
	}
	return d.functions.DSN, timeout
}

func (d functionDeps) TopQueries() yugabytedbfunc.QueryConfig {
	q := d.functions.TopQueries
	return d.queryConfig(q.Disabled, q.Limit, q.Timeout.Duration())
}

func (d functionDeps) RunningQueries() yugabytedbfunc.QueryConfig {
	q := d.functions.RunningQueries
	return d.queryConfig(q.Disabled, q.Limit, q.Timeout.Duration())
}

func (d functionDeps) queryConfig(disabled bool, limit int, timeout time.Duration) yugabytedbfunc.QueryConfig {
	if limit <= 0 {
		limit = 500
	}
	if timeout == 0 {
		timeout = d.timeout
	}
	return yugabytedbfunc.QueryConfig{
		Disabled: disabled,
		Limit:    limit,
		Timeout:  timeout,
	}
}
