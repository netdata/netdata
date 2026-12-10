// SPDX-License-Identifier: GPL-3.0-or-later

// Package failuresfunc renders the socket job's latest TCP failure sample.
package failuresfunc

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpoutcome"
)

const methodID = "network-connection-failures"

const help = "Recent outbound TCP connection failures grouped by initiating cgroup, socket network namespace, observed destination, and outcome. " +
	"Counts cover the retained window. Closed pending means the kernel saw the connection close before establishment with no classified error. " +
	"The observed destination can reflect a proxy, service, or address rewrite. " +
	"Unknown outcomes are counted when tracking admission fails or when an outcome cannot be classified. " +
	"A start lost before the window can complete during it."

func Methods(updateEvery int) []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{{
		ID:           methodID,
		FunctionName: methodID,
		Name:         "Recent outbound TCP connection failures",
		Help:         help,
		RequireCloud: true,
		ResponseType: "table",
		UpdateEvery:  updateEvery,
		RawRequest:   true,
		ManagedInfo:  true,
	}}
}

// Deps exposes the job's immutable published view without access to its probes.
type Deps interface {
	Load() *tcpoutcome.View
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
	// Match RequireCloud at the Agent boundary and enforce it on direct plugin requests.
	const sensitiveAccess = 0x0013
	mask, err := strconv.ParseUint(req.Permissions, 0, 64)
	if err != nil || mask&sensitiveAccess != sensitiveAccess {
		return funcapi.ErrorResponse(403, "Sensitive TCP failure access is required.")
	}
	if req.Info {
		return &funcapi.FunctionResponse{}
	}
	if response := canceled(ctx); response != nil {
		return response
	}
	view := h.deps.Load()
	if view == nil || !time.Now().Before(view.Expires) {
		return unavailable()
	}
	data := make([][]any, 0, len(view.Rows))
	for _, row := range view.Rows {
		if response := canceled(ctx); response != nil {
			return response
		}
		data = append(data, tableRow(row))
	}
	if response := canceled(ctx); response != nil {
		return response
	}
	now := time.Now()
	// A failed poll, replacement, or rotation can invalidate the view during rendering.
	if h.deps.Load() != view || !now.Before(view.Expires) {
		return unavailable()
	}
	partial := view.UnknownOutcomes != 0 || view.OmittedDetails != 0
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
		"columns":             columns,
		"data":                data,
		"default_sort_column": "last_seen",
		"retention_warning":   coverageMessage(view, now, partial),
		"partial":             partial,
		"tcp_failure_coverage": map[string]any{
			"from":             view.From.UnixMicro(),
			"through":          view.Through.UnixMicro(),
			"expires":          view.Expires.UnixMicro(),
			"pending":          view.Pending,
			"unknown_outcomes": view.UnknownOutcomes,
			"omitted_details":  view.OmittedDetails,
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

func unavailable() *funcapi.FunctionResponse {
	return funcapi.UnavailableResponse("A fresh TCP failure sample is unavailable.")
}

// The dashboard shows retention_warning even when there are no rows.
func coverageMessage(view *tcpoutcome.View, now time.Time, partial bool) string {
	title := "TCP failure observation window"
	if partial {
		title = "Partial TCP failure observations"
	} else if len(view.Rows) == 0 {
		title = "No classified unsuccessful TCP completions observed"
	}
	return fmt.Sprintf("%s. Window %s to %s. Sample age %s. Pending %d. Unknown outcomes %d. Omitted details %d.",
		title, view.From.UTC().Format(time.RFC3339), view.Through.UTC().Format(time.RFC3339),
		max(0, now.Sub(view.Through)).Truncate(time.Second), view.Pending, view.UnknownOutcomes, view.OmittedDetails)
}

func tableRow(row tcpoutcome.Row) []any {
	family := "IPv6"
	if row.Address.Is4() {
		family = "IPv4"
	}
	workload := row.Workload
	if workload == "" {
		workload = "Unresolved"
	}
	cgroup := strconv.FormatUint(row.CgroupID, 10)
	netns := strconv.FormatUint(uint64(row.NetNS), 10)
	destination := row.Address.String()
	id := strings.Join([]string{cgroup, netns, family, destination, strconv.Itoa(int(row.Port)), row.Outcome}, "|")
	return []any{
		workload, cgroup, netns, family, destination, row.Port, row.Outcome, row.Count,
		row.First.UnixMilli(), row.Last.UnixMilli(), id,
	}
}
