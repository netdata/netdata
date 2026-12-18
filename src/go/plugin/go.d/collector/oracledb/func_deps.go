// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

// oracledbFunctionHandler returns the Function router of a job. The router queries the job's connection pool,
// which satisfies oracledbfunc.Deps.
func oracledbFunctionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.funcRouter
}
