// SPDX-License-Identifier: GPL-3.0-or-later

// Package takeoverfunc serves the high availability takeover Function: an operator
// handover that makes this Agent's member the active member of one running group.
package takeoverfunc

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

const (
	methodTakeover = "takeover"
	// FunctionName is the public name, next to the status Function.
	FunctionName = "ha-takeover"
	paramGroup   = "group"
	// adminAccess is HTTP_ACCESS_MAP_OLD_ADMIN from src/libnetdata/user-auth/http-access.h: member access plus viewing
	// and editing Agent configuration. Only callers holding every bit may take over.
	adminAccess uint64 = 0x7b
)

const help = "Makes this Agent the active member of a high availability group: pass group:<name>. " +
	"The member takes over with a takeover epoch above every epoch it has seen, and the previous active member " +
	"steps down when it sees it; both collect until then. Requires permission to edit the Agent's configuration. " +
	"Without a group it changes nothing and lists the running groups."

// Deps is what the Function reads and changes.
type Deps interface {
	Groups() []status.Group
	// Promote asks the running group to take the active role; false when it does not run.
	Promote(group string) bool
}

func Declarations() []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{{
		ID:             methodTakeover,
		FunctionName:   FunctionName,
		Name:           "High Availability Takeover",
		Help:           help,
		ResponseType:   "table",
		RawRequest:     true,
		AcceptedParams: []string{paramGroup},
	}}
}

func New(deps Deps) funcapi.MethodHandler {
	return &handler{
		deps: deps,
	}
}

type handler struct {
	deps Deps
}

func (*handler) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) { return nil, nil }
func (*handler) Cleanup(context.Context)                                             {}

func (*handler) Handle(_ context.Context, method string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	return funcapi.NotFoundResponse(method)
}

// HandleRaw promotes the named group only for a data request with admin access that names a running group. Info,
// a request without a group and every refused request change nothing.
func (h *handler) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	if req.Method != methodTakeover {
		return funcapi.NotFoundResponse(req.Method)
	}
	if ctx.Err() != nil {
		return funcapi.ErrorResponse(499, "High availability takeover request canceled")
	}
	if req.Info {
		return h.table("", "")
	}
	if !permitted(req.Permissions) {
		return funcapi.ErrorResponse(403, "permission to edit the Agent's configuration is required")
	}
	params, err := funcapi.ParseRawParams(req)
	if err != nil {
		return funcapi.ErrorResponse(400, "invalid payload: %v", err)
	}
	if !slices.Contains(params.Names(), paramGroup) {
		return h.table("", "")
	}
	group, err := params.Text(paramGroup)
	if err != nil {
		return funcapi.ErrorResponse(400, "%v", err)
	}
	group = strings.TrimSpace(group)
	if group == "" {
		return funcapi.ErrorResponse(400, "group is empty")
	}
	if !h.deps.Promote(group) {
		return funcapi.ErrorResponse(404, "group %q is not running on this Agent", group)
	}
	return h.table(group, "takeover requested")
}

func permitted(permissions string) bool {
	mask, err := strconv.ParseUint(permissions, 0, 64)
	return err == nil && mask&adminAccess == adminAccess
}

// table lists the running groups with the local member's role; result marks the group a takeover was requested for.
func (h *handler) table(requested, result string) *funcapi.FunctionResponse {
	rows := [][]any{}
	for _, g := range h.deps.Groups() {
		var role string
		var epoch any
		for _, m := range g.Members {
			if m.Local {
				role, epoch = string(m.Role), m.Epoch
			}
		}
		var res string
		if g.Name == requested {
			res = result
		}
		rows = append(rows, []any{g.Name, role, epoch, res})
	}
	cols := funcapi.Columns(columns(), func(c funcapi.ColumnMeta) funcapi.ColumnMeta { return c })
	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              help,
		Columns:           cols.BuildColumns(),
		Data:              rows,
		DefaultSortColumn: "Group",
	}
}

func columns() []funcapi.ColumnMeta {
	return []funcapi.ColumnMeta{
		{
			Name:      "Group",
			Tooltip:   "High availability group, named after its job",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Sortable:  true,
			UniqueKey: true,
			Filter:    funcapi.FieldFilterMultiselect,
		},
		{
			Name:     "Role",
			Tooltip:  "Role of this Agent's member when the request arrived",
			Type:     funcapi.FieldTypeString,
			Visible:  true,
			Sortable: true,
			Filter:   funcapi.FieldFilterMultiselect,
		},
		{
			Name:      "Takeover Epoch",
			Tooltip:   "Epoch of this Agent's latest takeover in the group when the request arrived",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Sortable:  true,
			Transform: funcapi.FieldTransformNumber,
			Filter:    funcapi.FieldFilterRange,
		},
		{
			Name:     "Result",
			Tooltip:  "takeover requested for the group this request named; the member takes over at its next decision",
			Type:     funcapi.FieldTypeString,
			Visible:  true,
			Sortable: true,
			Filter:   funcapi.FieldFilterMultiselect,
		},
	}
}
