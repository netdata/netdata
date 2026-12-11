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
	if req.Method != methodID {
		return funcapi.NotFoundResponse(req.Method)
	}
	// RequireCloud enforces this mask at the Agent boundary. Direct plugin calls also need it.
	const sensitiveAccess = 0x0013
	mask, err := strconv.ParseUint(req.Permissions, 0, 64)
	if err != nil || mask&sensitiveAccess != sensitiveAccess {
		return funcapi.ErrorResponse(403, "Sensitive TCP retransmission access is required.")
	}
	if req.Info {
		return &funcapi.FunctionResponse{}
	}
	if response := canceled(ctx); response != nil {
		return response
	}

	view := h.deps.Load()
	// Allow one healthy publication during rendering without following a new attachment.
	for range 2 {
		age, fresh := view.SampleAge()
		if !fresh {
			break
		}
		response := h.table(ctx, view, age)
		if response.RawResponse == nil {
			return response
		}
		current := h.deps.Load()
		if errResponse := canceled(ctx); errResponse != nil {
			return errResponse
		}
		if !view.SameAttachment(current) {
			break
		}
		if current != view {
			view = current
			continue
		}
		if _, fresh := view.SampleAge(); fresh {
			return response
		}
		break
	}
	return funcapi.UnavailableResponse("A fresh TCP retransmission sample is unavailable.")
}

func (h *Handler) table(ctx context.Context, view *tcpretransmit.View, age time.Duration) *funcapi.FunctionResponse {
	data := make([][]any, 0, len(view.Rows))
	var bounds rangeBounds
	for _, row := range view.Rows {
		if response := canceled(ctx); response != nil {
			return response
		}
		lastAffected := sampleTime(view, row.LastAffected).UnixMicro()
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
	return funcapi.RawResponse(map[string]any{
		"status":              200,
		"v":                   3,
		"type":                "table",
		"has_history":         false,
		"show_ids":            false,
		"update_every":        h.updateEvery,
		"help":                help,
		"expires":             0,
		"required_params":     []any{},
		"accepted_params":     []string{},
		"columns":             schema,
		"data":                data,
		"default_sort_column": "latest_segments",
		"retention_warning":   coverageMessage(view, age, partial),
		"partial":             partial,
		"tcp_retransmission_coverage": map[string]any{
			"from":                sampleTime(view, view.From).UnixMicro(),
			"through":             view.Through.UnixMicro(),
			"latest_from":         sampleTime(view, view.LatestFrom).UnixMicro(),
			"scan_start":          sampleTime(view, view.ScanStart).UnixMicro(),
			"scan_end":            sampleTime(view, view.ScanEnd).UnixMicro(),
			"age_usec":            age.Microseconds(),
			"expires":             sampleTime(view, view.Expires).UnixMicro(),
			"latest_grouped":      view.LatestGrouped,
			"latest_unattributed": view.LatestUnattributed,
			"window_grouped":      view.WindowGrouped,
			"window_unattributed": view.WindowUnattributed,
			"untracked":           view.Untracked,
			"warmup":              view.Warmup,
			"churn":               view.Churn,
			"cadence":             view.Cadence,
			"detail_gap":          view.DetailGap,
		},
	})
}

func canceled(ctx context.Context) *funcapi.FunctionResponse {
	switch ctx.Err() {
	case context.Canceled:
		return funcapi.ErrorResponse(499, "Request cancelled.")
	case context.DeadlineExceeded:
		return funcapi.ErrorResponse(504, "Deadline exceeded.")
	}
	return nil
}

// Use the latest cut as the wall-clock anchor for the monotonic sample boundaries.
func sampleTime(view *tcpretransmit.View, t time.Time) time.Time {
	return view.Through.Add(t.Sub(view.Through))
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
	format := func(t time.Time) string { return sampleTime(view, t).UTC().Format(stamp) }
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
	family := "IPv6"
	if row.Address.Is4() {
		family = "IPv4"
	}
	workload := row.Workload
	if workload == "" {
		workload = "Unresolved"
	}
	cgroup := strconv.FormatUint(row.CgroupID, 10)
	netns := strconv.FormatUint(row.NetNS, 10)
	destination := row.Address
	if row.Scope != 0 {
		destination = destination.WithZone(strconv.FormatUint(uint64(row.Scope), 10))
	}
	peer := destination.String()
	id := strings.Join([]string{cgroup, netns, family, peer, strconv.Itoa(int(row.Port))}, "|")
	return []any{workload, cgroup, netns, family, peer, row.Port, row.LatestSegments, row.WindowSegments, lastAffected, id}
}
