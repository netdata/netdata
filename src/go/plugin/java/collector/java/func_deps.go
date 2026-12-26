// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"sort"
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
	for key, t := range c.targets {
		row := javafunc.Application{Name: t.Application, PID: t.PID, Instance: key, Status: t.Status, Detail: t.Detail,
			HTTP: "Not observed", Pools: "Not observed", LastSample: "Never", Restart: t.Residual}
		if !c.allows(t.UID) {
			row.Status, row.Detail = "Excluded", "Service account excluded by job configuration"
		} else if app, ok := observed[key]; ok {
			row.HTTP, row.Pools = app.HTTP, app.Pools
			if !app.LastSeen.IsZero() {
				row.LastSample = app.LastSeen.UTC().Format(time.RFC3339)
			}
			if t.Status == protocol.Attached || t.Status == protocol.Unknown {
				switch {
				case app.Fresh:
					row.Status = "Collecting"
				case !app.LastSeen.IsZero():
					row.Status = "No fresh data"
				case t.Status == protocol.Attached:
					row.Status = "Waiting for data"
				}
			}
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].PID < rows[j].PID })
	return rows
}

func javaFunctionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.funcRouter
}
