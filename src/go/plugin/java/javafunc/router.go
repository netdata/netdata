// SPDX-License-Identifier: GPL-3.0-or-later

// Package javafunc exposes only the current read-only application snapshot.
package javafunc

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/functions"
)

type Application struct {
	Name, Instance, Status, HTTP, Pools, LastSample, Detail string
	PID                                                     int
	Restart                                                 bool
}

type Source interface{ Applications() []Application }

type Router struct {
	Source Source
	Output *netdataapi.API
}

const (
	Name = "java:applications"
	help = "Java applications, live instrumentation status and fresh HTTP and HikariCP coverage"
	// SIGNED_ID | SAME_SPACE | SENSITIVE_DATA, as for the passive JVM table.
	access = 0x13
)

func (r Router) Register() {
	r.Output.FUNCTIONGLOBAL(netdataapi.FunctionGlobalOpts{Name: Name, Help: help, Tags: "top", Timeout: 5, Access: "0x" + strconv.FormatInt(access, 16), Priority: 100, Version: 1})
}

func (r Router) HandleCall(ctx context.Context, call functions.Call) error {
	mask, err := strconv.ParseUint(call.Access, 0, 32)
	switch {
	case call.Method != Name:
		return r.HandleReject(ctx, call.UID, 404)
	case err != nil || mask&access != access:
		return r.HandleReject(ctx, call.UID, 403)
	case call.HasPayload || !validArgs(call.Args):
		return r.HandleReject(ctx, call.UID, 400)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Cloud switches to POST for v3. This snapshot only accepts GET requests.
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
	if len(call.Args) == 0 {
		payload["columns"] = columns()
		payload["default_sort_column"] = "Application"
		rows := make([][]any, 0)
		for _, app := range r.Source.Applications() {
			rows = append(rows, []any{app.Name, app.Instance, app.PID, app.Status, app.HTTP, app.Pools, app.LastSample, app.Restart, app.Detail})
		}
		payload["data"] = rows
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return r.HandleReject(ctx, call.UID, 500)
	}
	r.reply(call.UID, 200, data)
	return nil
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

func (r Router) reply(uid string, code int, data []byte) {
	r.Output.FUNCRESULT(netdataapi.FunctionResult{UID: uid, Code: strconv.Itoa(code), ContentType: "application/json", ExpireTimestamp: "0", Payload: string(data)})
}
func (r Router) HandleReject(_ context.Context, uid string, code int) error {
	r.reply(uid, code, functions.BuildJSONPayload(code, "Java Function request rejected"))
	return nil
}

// Calls read a bounded in-memory snapshot synchronously. There is no queued work.
func (Router) HandleCancel(context.Context, string) error { return nil }
func (Router) HandleQuit(context.Context) error           { return nil }
