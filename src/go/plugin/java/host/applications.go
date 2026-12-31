// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/ingest"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/javafunc"
)

// unnamedApplication is shown for a JVM whose JAR is not known.
const unnamedApplication = "java"

func applicationName(p jvm.Process) string { return cmp.Or(p.Application.Name, unnamedApplication) }

func ownerName(p jvm.Process) string { return cmp.Or(p.Unit, p.Application.Account) }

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
			Name:   applicationName(t.Process),
			Owner:  ownerName(t.Process),
			PID:    t.PID,
			Status: a.status,
			Detail: a.detail,
			HTTP:   app.HTTP,
			Pools:  app.Pools,
			JAR:    t.JAR,
			JVM:    t.label,
		}
		if reg := h.registrations[t.Application]; reg != nil {
			row.Charts = reg.charts[instance]
		}
		job := t.Application.JobName()
		switch cause := h.recentFailure(t.Application, now); {
		case h.registrations[t.Application] != nil:
		case a.status != statusNotMonitored:
		case cause != nil:
			row.Detail = fmt.Sprintf("The job %s has not started: %v. Netdata tries again every minute.", job, cause)
		default:
			row.Detail = h.discovery.WhyNoJob(t.Application, holders[job])
		}
		if !app.LastSeen.IsZero() {
			row.LastSample = app.LastSeen.UTC().Format(time.RFC3339)
		}
		rows = append(rows, row)
	}
	// The dashboard keeps this order of the JVMs of one application.
	slices.SortFunc(rows, func(a, b javafunc.Application) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Owner, b.Owner), cmp.Compare(a.PID, b.PID))
	})
	return rows, nil
}
