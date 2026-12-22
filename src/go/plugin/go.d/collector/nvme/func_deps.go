// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package nvme

import (
	"cmp"
	"slices"
	"sync/atomic"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/nvme/nvmefunc"
)

type functionDeps struct {
	snapshot *atomic.Pointer[nvmefunc.Snapshot]
}

func (d functionDeps) CurrentSnapshot() *nvmefunc.Snapshot { return d.snapshot.Load() }

func nvmeMethods() []funcapi.FunctionConfig { return nvmefunc.Methods(defaultUpdateEvery) }

func nvmeFunctionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.funcRouter
}

// newSnapshot copies the controllers' rows into an immutable snapshot.
func (c *Collector) newSnapshot() *nvmefunc.Snapshot {
	rows := make([]nvmefunc.Controller, 0, len(c.controllers))
	for _, ctrl := range c.controllers {
		rows = append(rows, ctrl.row)
	}
	slices.SortFunc(rows, func(a, b nvmefunc.Controller) int { return cmp.Compare(a.Device, b.Device) })
	return &nvmefunc.Snapshot{
		CollectedAt: time.Now(),
		ListedAt:    c.listedAt,
		Controllers: rows,
	}
}

func (v *smartValues) health() nvmefunc.Health {
	return nvmefunc.Health{
		CriticalWarnings: v.criticalWarnings,
		Temperature:      v.temperature,
		PercentageUsed:   v.percentageUsed,
		AvailableSpare:   v.availableSpare,
		SpareThreshold:   v.spareThreshold,
		DataRead:         v.dataRead,
		DataWritten:      v.dataWritten,
		PowerOnTime:      v.powerOnTime,
		PowerCycles:      v.powerCycles,
		UnsafeShutdowns:  v.unsafeShutdowns,
		MediaErrors:      v.mediaErrors,
		ErrorLogEntries:  v.errorLogEntries,
		WarningTempTime:  v.warningTempTime,
		CriticalTempTime: v.criticalTempTime,
	}
}
