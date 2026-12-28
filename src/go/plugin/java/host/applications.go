// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"cmp"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/ingest"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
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
	observed := make(map[string]ingest.Application)
	if h.registration != nil {
		for _, app := range h.registration.ingress.Snapshot(h.sys.Now(), SourceMaxAge) {
			observed[app.Instance] = app
		}
	}
	rows := make([]javafunc.Application, 0, len(h.targets))
	for id, target := range h.targets {
		instance := id.String()
		row := javafunc.Application{
			Name:       cmp.Or(target.Application.Name, unnamedApplication),
			Service:    target.Application.Service,
			Account:    target.Application.Account,
			JAR:        target.JAR,
			Instance:   instance,
			PID:        target.PID,
			Status:     target.Status,
			HTTP:       "Not observed",
			Pools:      "Not observed",
			LastSample: "Never",
			Restart:    target.MayBeLoaded,
			Detail:     target.Detail,
		}
		if app, ok := observed[instance]; ok {
			row.Status = exportStatus(target.Status, app)
			row.HTTP, row.Pools = app.HTTP, app.Pools
			if !app.LastSeen.IsZero() {
				row.LastSample = app.LastSeen.UTC().Format(time.RFC3339)
			}
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b javafunc.Application) int { return cmp.Compare(a.PID, b.PID) })
	return rows, nil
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
