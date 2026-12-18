// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

// The Functions get the job's connection pool itself: it satisfies oracledbfunc.Deps.
func oracledbFunctionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.funcRouter
}
