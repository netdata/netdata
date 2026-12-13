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
	"Counts cover unsuccessful completions in the retained window. " +
	"A scan can see zero pending attempts before the final row update. Check the next scan after activity stops. " +
	"Closed pending means the kernel saw the connection close before establishment with no classified error. " +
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
	// A healthy poll also replaces the view. Render its rows and coverage
	// together, but never chase publications indefinitely.
	for range 2 {
		if _, fresh := view.SampleAge(); !fresh {
			return unavailable()
		}
		var bounds rangeBounds
		data := make([][]any, 0, len(view.Rows))
		for _, row := range view.Rows {
			if response := canceled(ctx); response != nil {
				return response
			}
			bounds.port = max(bounds.port, float64(row.Port))
			bounds.count = max(bounds.count, float64(row.Count))
			bounds.firstSeen = max(bounds.firstSeen, float64(row.First.UnixMilli()))
			bounds.lastSeen = max(bounds.lastSeen, float64(row.Last.UnixMilli()))
			data = append(data, tableRow(row))
		}
		if response := canceled(ctx); response != nil {
			return response
		}
		age, fresh := view.SampleAge()
		current := h.deps.Load()
		if current != view {
			view = current
			continue
		}
		if !fresh {
			return unavailable()
		}
		return h.table(view, age, data, bounds)
	}
	return unavailable()
}

func (h *Handler) table(view *tcpoutcome.View, age time.Duration, data [][]any, bounds rangeBounds) *funcapi.FunctionResponse {
	schema := columns
	if len(data) != 0 {
		schema = bounds.columns()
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
		"columns":             schema,
		"data":                data,
		"default_sort_column": "last_seen",
		"retention_warning":   coverageMessage(view, age, partial),
		"partial":             partial,
		"tcp_failure_coverage": map[string]any{
			"from":             view.From.UnixMicro(),
			"through":          view.Through.UnixMicro(),
			"scan_start":       view.ScanStart.UnixMicro(),
			"scan_end":         view.Through.UnixMicro(),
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
func coverageMessage(view *tcpoutcome.View, age time.Duration, partial bool) string {
	title := "TCP failure observation window"
	if partial {
		title = "Partial TCP failure observations"
	} else if len(view.Rows) == 0 {
		title = "No classified unsuccessful TCP completions observed"
	}
	const stamp = "2006-01-02T15:04:05.000000Z"
	return fmt.Sprintf("%s. Window from %s through scan end. Scan %s to %s. Sample age %s. "+
		"Pending %d. Unknown outcomes %d. Omitted details %d. Live counts and times can differ for one poll.",
		title, view.From.UTC().Format(time.RFC3339), view.ScanStart.UTC().Format(stamp), view.Through.UTC().Format(stamp),
		age.Truncate(time.Second), view.Pending, view.UnknownOutcomes, view.OmittedDetails)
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
