// SPDX-License-Identifier: GPL-3.0-or-later

// Package acceptfunc renders the socket job's recent TCP accept queue overflows.
package acceptfunc

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/socket/internal/samplefunc"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpaccept"
)

const methodID = "network-tcp-accept-overflows"

const help = "Recent TCP accept queue overflow events during inbound TCP handling, grouped by listener. " +
	"A client can trigger several overflow events. " +
	"Compare the latest interval with the rolling window to see whether overflows are ongoing. " +
	"Last affected sample end is the end of the last interval with an overflow."

func Methods(updateEvery int) []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{{
		ID:           methodID,
		FunctionName: methodID,
		Name:         "Recent TCP accept queue overflows",
		Help:         help,
		RequireCloud: true,
		ResponseType: "table",
		UpdateEvery:  updateEvery,
		RawRequest:   true,
		ManagedInfo:  true,
	}}
}

func New(source samplefunc.Source[*tcpaccept.View], updateEvery int) funcapi.RawMethodHandler {
	return &samplefunc.Handler[*tcpaccept.View]{
		Method:             methodID,
		DeniedMessage:      "Sensitive TCP accept overflow access is required.",
		UnavailableMessage: "A fresh TCP accept overflow sample is unavailable.",
		UpdateEvery:        updateEvery,
		Source:             source,
		Table:              table,
	}
}

func table(ctx context.Context, view *tcpaccept.View, age time.Duration, updateEvery int) *funcapi.FunctionResponse {
	data := make([][]any, 0, len(view.Rows))
	var bounds rangeBounds
	for _, row := range view.Rows {
		if response := samplefunc.Canceled(ctx); response != nil {
			return response
		}
		lastAffected := view.Time(row.LastAffected).UnixMicro()
		bounds.port = max(bounds.port, float64(row.Port))
		bounds.latest = max(bounds.latest, float64(row.LatestOverflows))
		bounds.window = max(bounds.window, float64(row.WindowOverflows))
		bounds.lastAffected = max(bounds.lastAffected, float64(lastAffected))
		data = append(data, tableRow(row, lastAffected))
	}
	schema := columns
	if len(data) > 0 {
		schema = bounds.columns()
	}
	partial := view.WindowUnattributed > 0 || view.ObservationErrors > 0
	coverage := samplefunc.Coverage(&view.Sample, age)
	coverage["observation_errors"] = view.ObservationErrors
	return funcapi.RawResponse(map[string]any{
		"status":                       200,
		"v":                            3,
		"type":                         "table",
		"has_history":                  false,
		"show_ids":                     false,
		"update_every":                 updateEvery,
		"help":                         help,
		"expires":                      0,
		"required_params":              []any{},
		"accepted_params":              []string{},
		"columns":                      schema,
		"data":                         data,
		"default_sort_column":          "latest_overflows",
		"retention_warning":            coverageMessage(view, age),
		"partial":                      partial,
		"tcp_accept_overflow_coverage": coverage,
	})
}

// The dashboard displays retention_warning even when there are no rows.
func coverageMessage(view *tcpaccept.View, age time.Duration) string {
	var message strings.Builder
	if view.WindowUnattributed > 0 {
		message.WriteString("TCP accept overflow attribution is incomplete. ")
	}
	if len(view.Rows) == 0 {
		message.WriteString("No grouped overflows observed in the displayed window. ")
	}
	samplefunc.WriteSampleTimes(&message, &view.Sample, age)
	fmt.Fprintf(&message, "Latest overflows, %d grouped and %d unattributed. Window overflows, %d grouped and %d unattributed. "+
		"Observation errors since attachment, %d.",
		view.LatestGrouped, view.LatestUnattributed, view.WindowGrouped,
		view.WindowUnattributed, view.ObservationErrors)
	if view.ObservationErrors > 0 {
		message.WriteString(" Observation errors indicate uncertain coverage. The number of missed overflows is unknown.")
	}
	if view.Warmup {
		message.WriteString(" The attachment is still building its first minute of observations.")
	}
	if view.Churn {
		message.WriteString(" Distinct listeners shortened retention.")
	}
	if view.Cadence {
		message.WriteString(" Whole intervals and polling cadence set these bounds.")
	}
	if view.DetailGap {
		message.WriteString(" The displayed window starts after a TCP accept overflow detail gap.")
	}
	return message.String()
}

func tableRow(row tcpaccept.Row, lastAffected int64) []any {
	family, address := samplefunc.Address(row.Address, row.Scope)
	// netip.WithZone ignores IPv4, but a listener can bind to a device in either family.
	if row.Address.Is4() && row.Scope != 0 {
		address += "%" + strconv.FormatUint(uint64(row.Scope), 10)
	}
	workload := row.Workload
	if workload == "" {
		workload = "Unresolved"
	}
	cgroup := strconv.FormatUint(row.CgroupID, 10)
	netns := strconv.FormatUint(row.NetNS, 10)
	listener := strconv.FormatUint(row.Listener, 10)
	id := netns + "|" + listener
	return []any{
		workload, cgroup, netns, listener, family, address, row.Port,
		row.LatestOverflows, row.WindowOverflows, lastAffected, id,
	}
}
