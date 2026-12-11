// SPDX-License-Identifier: GPL-3.0-or-later

// Package retransmitfunc renders the socket job's recent TCP retransmissions.
package retransmitfunc

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/socket/internal/samplefunc"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpretransmit"
)

const methodID = "network-tcp-retransmissions"

const help = "Recent TCP segment retransmissions on observed, established outbound connections, grouped by the " +
	"connecting cgroup, socket network namespace, and observed peer. The cgroup is recorded at connect. " +
	"Compare the latest interval with the rolling window to see whether retries are ongoing. " +
	"Last affected sample end is the end of the last interval with a retry. " +
	"The observed peer can reflect address translation."

func Methods(updateEvery int) []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{{
		ID:           methodID,
		FunctionName: methodID,
		Name:         "Recent outbound TCP retransmissions",
		Help:         help,
		RequireCloud: true,
		ResponseType: "table",
		UpdateEvery:  updateEvery,
		RawRequest:   true,
		ManagedInfo:  true,
	}}
}

// Deps exposes the socket job's published view without access to the probes.
type Deps interface {
	Load() *tcpretransmit.View
}

type Handler struct {
	deps        Deps
	updateEvery int
}

func New(deps Deps, updateEvery int) *Handler {
	return &Handler{deps: deps, updateEvery: updateEvery}
}

func (*Handler) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) {
	return nil, nil
}

func (*Handler) Cleanup(context.Context) {}

func (*Handler) Handle(_ context.Context, method string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	return funcapi.NotFoundResponse(method)
}

func (h *Handler) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	return samplefunc.Handle(ctx, req, methodID, "Sensitive TCP retransmission access is required.",
		"A fresh TCP retransmission sample is unavailable.", h.deps, h.table)
}

func (h *Handler) table(ctx context.Context, view *tcpretransmit.View, age time.Duration) *funcapi.FunctionResponse {
	data := make([][]any, 0, len(view.Rows))
	var bounds rangeBounds
	for _, row := range view.Rows {
		if response := samplefunc.Canceled(ctx); response != nil {
			return response
		}
		lastAffected := view.Time(row.LastAffected).UnixMicro()
		bounds.port = max(bounds.port, float64(row.Port))
		bounds.latest = max(bounds.latest, float64(row.LatestSegments))
		bounds.window = max(bounds.window, float64(row.WindowSegments))
		bounds.lastAffected = max(bounds.lastAffected, float64(lastAffected))
		data = append(data, tableRow(row, lastAffected))
	}
	schema := columns
	if len(data) > 0 {
		schema = bounds.columns()
	}
	partial := view.WindowUnattributed > 0 || view.Untracked > 0
	coverage := samplefunc.Coverage(&view.Sample, age)
	coverage["untracked"] = view.Untracked
	return funcapi.RawResponse(map[string]any{
		"status":                      200,
		"v":                           3,
		"type":                        "table",
		"has_history":                 false,
		"show_ids":                    false,
		"update_every":                h.updateEvery,
		"help":                        help,
		"expires":                     0,
		"required_params":             []any{},
		"accepted_params":             []string{},
		"columns":                     schema,
		"data":                        data,
		"default_sort_column":         "latest_segments",
		"retention_warning":           coverageMessage(view, age, partial),
		"partial":                     partial,
		"tcp_retransmission_coverage": coverage,
	})
}

// The dashboard displays retention_warning even when there are no rows.
func coverageMessage(view *tcpretransmit.View, age time.Duration, partial bool) string {
	var message strings.Builder
	if partial {
		message.WriteString("TCP retransmission attribution is incomplete. ")
	}
	if len(view.Rows) == 0 {
		message.WriteString("No grouped retries observed in the displayed window. ")
	}
	const stamp = "2006-01-02T15:04:05.000000Z"
	format := func(t time.Time) string { return view.Time(t).UTC().Format(stamp) }
	fmt.Fprintf(&message, "Window %s through %s. Latest interval began %s. Scan %s to %s. Sample age %s. "+
		"Latest segments: %d grouped, %d unattributed. Window segments: %d grouped, %d unattributed. "+
		"Untracked opens since attach: %d.",
		format(view.From), format(view.Through), format(view.LatestFrom), format(view.ScanStart), format(view.ScanEnd),
		age.Truncate(time.Millisecond), view.LatestGrouped, view.LatestUnattributed, view.WindowGrouped,
		view.WindowUnattributed, view.Untracked)
	if view.Untracked > 0 {
		message.WriteString(" Retransmissions on untracked opens are unknown.")
	}
	if view.Warmup {
		message.WriteString(" The attachment is still building its first minute of observations.")
	}
	if view.Churn {
		message.WriteString(" Distinct workload and peer groups shortened retention.")
	}
	if view.Cadence {
		message.WriteString(" Whole intervals and polling cadence set these bounds.")
	}
	if view.DetailGap {
		message.WriteString(" The displayed window starts after a TCP retransmission detail gap.")
	}
	return message.String()
}

func tableRow(row tcpretransmit.Row, lastAffected int64) []any {
	family, peer := samplefunc.Address(row.Address, row.Scope)
	workload := row.Workload
	if workload == "" {
		workload = "Unresolved"
	}
	cgroup := strconv.FormatUint(row.CgroupID, 10)
	netns := strconv.FormatUint(row.NetNS, 10)
	id := strings.Join([]string{cgroup, netns, family, peer, strconv.Itoa(int(row.Port))}, "|")
	return []any{workload, cgroup, netns, family, peer, row.Port, row.LatestSegments, row.WindowSegments, lastAffected, id}
}
