// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"sync/atomic"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/smartctl/internal/disks"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/smartctl/smartctlfunc"
)

type functionDeps struct {
	snapshot *atomic.Pointer[disks.Snapshot]
}

func (d functionDeps) CurrentSnapshot() *disks.Snapshot { return d.snapshot.Load() }

func smartctlMethods() []funcapi.FunctionConfig { return smartctlfunc.Methods(defaultUpdateEvery) }

func smartctlFunctionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.funcRouter
}
