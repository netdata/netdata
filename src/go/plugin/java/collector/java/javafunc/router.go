// SPDX-License-Identifier: GPL-3.0-or-later

// Package javafunc exposes only the current read-only application snapshot.
package javafunc

import (
	"context"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

type Application struct {
	Name, Instance, Status, HTTP, Pools, LastSample, Detail string
	PID                                                     int
	Restart                                                 bool
}

type Source interface{ Applications() []Application }

type handler struct {
	source Source
}

const (
	method = "applications"
	help   = "Java applications, live instrumentation status and fresh HTTP and HikariCP coverage"
	// SIGNED_ID | SAME_SPACE | SENSITIVE_DATA, as for the passive JVM table.
	access = 0x13
)

func Methods() []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{{
		ID:           method,
		Help:         help,
		RequireCloud: true,
		RawRequest:   true,
		// Cloud switches to POST for v3. This snapshot only accepts GET requests.
		Version:        1,
		TimeoutSeconds: 5,
	}}
}

func New(source Source) funcapi.RawMethodHandler {
	return &handler{source: source}
}

func (*handler) Cleanup(context.Context) {}

func (*handler) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) {
	return nil, nil
}

func (*handler) Handle(_ context.Context, id string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	return funcapi.NotFoundResponse(id)
}

func (h *handler) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	mask, err := strconv.ParseUint(req.Permissions, 0, 32)
	switch {
	case req.Method != method:
		return funcapi.NotFoundResponse(req.Method)
	case err != nil || mask&access != access:
		return funcapi.ErrorResponse(403, "Java Function request rejected")
	case req.HasPayload || len(req.Payload) != 0 || !validArgs(req.Args):
		return funcapi.ErrorResponse(400, "Java Function request rejected")
	case ctx.Err() != nil:
		return funcapi.UnavailableResponse("Java Function request canceled")
	}
	payload := map[string]any{
		"v":               1,
		"type":            "table",
		"status":          200,
		"update_every":    1,
		"has_history":     false,
		"help":            help,
		"accepted_params": []string{},
		"required_params": []string{},
	}
	if len(req.Args) == 0 {
		payload["columns"] = columns()
		payload["default_sort_column"] = "Application"
		rows := make([][]any, 0)
		for _, app := range h.source.Applications() {
			rows = append(rows, []any{app.Name, app.Instance, app.PID, app.Status, app.HTTP, app.Pools, app.LastSample, app.Restart, app.Detail})
		}
		payload["data"] = rows
	}
	return funcapi.RawResponse(payload)
}

func validArgs(args []string) bool {
	if len(args) == 0 {
		return true
	}
	if args[0] != "info" {
		return false
	}

	// Cloud includes the selected time range on metadata probes even for live-only tables.
	seen := make(map[string]bool)
	for _, arg := range args[1:] {
		name, seconds, ok := strings.Cut(arg, ":")
		if !ok || (name != funcapi.ParamAfter && name != funcapi.ParamBefore) || seen[name] {
			return false
		}
		if _, err := strconv.ParseInt(seconds, 10, 64); err != nil {
			return false
		}
		seen[name] = true
	}
	return true
}

func columns() map[string]any {
	var cols []funcapi.ColumnMeta
	for _, name := range []string{"Application", "Instance", "PID", "Status", "HTTP", "Pools", "Last sample", "Restart to unload", "Details"} {
		col := funcapi.ColumnMeta{Name: name, Tooltip: name, Type: funcapi.FieldTypeString, Visible: name != "Instance" && name != "Details", Sortable: true, UniqueKey: name == "Instance", Filter: funcapi.FieldFilterMultiselect}
		switch name {
		case "PID":
			col.Type, col.Filter = funcapi.FieldTypeInteger, funcapi.FieldFilterRange
		case "Restart to unload":
			col.Type = funcapi.FieldTypeBoolean
			col.Tooltip = "Restart the application to remove instrumentation that was or may have been loaded"
		case "Last sample":
			col.Tooltip = "Newest observed source sample in UTC"
		}
		cols = append(cols, col)
	}
	return funcapi.Columns(cols, func(c funcapi.ColumnMeta) funcapi.ColumnMeta { return c }).BuildColumns()
}
