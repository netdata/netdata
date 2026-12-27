// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"cmp"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/internal/ingest"
	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/javafunc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

type functionDeps struct {
	collector *Collector
}

func (d functionDeps) Applications() []javafunc.Application {
	c := d.collector
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.LiveInstrumentation {
		return nil
	}
	observed := make(map[string]ingest.Application)
	for _, app := range c.ingress.Snapshot(c.now(), sourceMaxAge) {
		observed[app.Instance] = app
	}
	rows := make([]javafunc.Application, 0, len(c.targets))
	for instance, target := range c.targets {
		row := javafunc.Application{
			Name:       target.Application,
			Instance:   instance,
			PID:        target.PID,
			Status:     target.Status,
			HTTP:       "Not observed",
			Pools:      "Not observed",
			LastSample: "Never",
			Restart:    target.MayBeLoaded,
			Detail:     target.Detail,
		}
		if !c.selects(target.Process) {
			row.Status, row.Detail = statusExcluded, detailExcluded
		} else if app, ok := observed[instance]; ok {
			row.Status = exportStatus(target.Status, app)
			row.HTTP, row.Pools = app.HTTP, app.Pools
			if !app.LastSeen.IsZero() {
				row.LastSample = app.LastSeen.UTC().Format(time.RFC3339)
			}
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b javafunc.Application) int { return cmp.Compare(a.PID, b.PID) })
	return rows
}

// exportStatus replaces an attachment outcome with what the JVM has exported since.
func exportStatus(outcome string, app ingest.Application) string {
	if outcome != protocol.Attached && outcome != protocol.Unknown {
		return outcome
	}
	switch {
	case app.Fresh:
		return statusCollecting
	case !app.LastSeen.IsZero():
		return statusNoFreshData
	case outcome == protocol.Attached:
		return statusWaitingForData
	}
	return outcome
}

func javaFunctionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.funcRouter
}
