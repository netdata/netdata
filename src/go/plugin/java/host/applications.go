// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"cmp"
	"maps"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/ingest"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/javafunc"
)

// unnamedApplication is shown for a JVM whose JAR is not known.
const unnamedApplication = "java"

// Applications describes every JVM of the host, whether or not a job monitors it.
func (h *Host) Applications() ([]javafunc.Application, error) {
	if h.failed() {
		return nil, ErrStopped
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.listErr != nil {
		return nil, h.listErr
	}
	now := h.sys.Now()
	exports := make(map[string]ingest.Application)
	for _, reg := range h.registrations {
		maps.Copy(exports, reg.exports(now))
	}
	holders := make(map[string]jvm.Application, len(h.registrations))
	for app := range h.registrations {
		holders[app.JobName()] = app
	}
	rows := make([]javafunc.Application, 0, len(h.targets))
	for id, t := range h.targets {
		instance := id.String()
		app := exports[instance]
		a := h.assess(t).withExport(app)
		if (a.status == statusWaitingForData || a.status == statusNoFreshData) && h.isCrowded(t.UID, now) {
			a.detail = detailCrowded
		}
		row := javafunc.Application{
			Name:       cmp.Or(t.Application.Name, unnamedApplication),
			Service:    t.Application.Service,
			Account:    t.Application.Account,
			JAR:        t.JAR,
			Instance:   instance,
			PID:        t.PID,
			Status:     a.status,
			HTTP:       cmp.Or(app.HTTP, "Not observed"),
			Pools:      cmp.Or(app.Pools, "Not observed"),
			LastSample: "Never",
			Restart:    a.mayBeLoaded,
			Detail:     a.detail,
		}
		if job := t.Application.JobName(); h.registrations[t.Application] != nil {
			row.Job = job
		} else if a.status == statusNotMonitored {
			row.Detail = h.discovery.WhyNoJob(t.Application, holders[job])
		}
		if !app.LastSeen.IsZero() {
			row.LastSample = app.LastSeen.UTC().Format(time.RFC3339)
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b javafunc.Application) int { return cmp.Compare(a.PID, b.PID) })
	return rows, nil
}
