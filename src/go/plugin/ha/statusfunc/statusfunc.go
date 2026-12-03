// SPDX-License-Identifier: GPL-3.0-or-later

// Package statusfunc serves the high availability status Function: one row per
// member of every running group on this Agent.
package statusfunc

import (
	"context"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

const (
	methodStatus = "status"
	// FunctionName is the public name. It is flat, so the UI lists it with the
	// host's other system Functions.
	FunctionName = "ha-status"
)

// Deps is the status the Function reads.
type Deps interface {
	Groups() []status.Group
}

func Declarations() []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{{
		ID:           methodStatus,
		FunctionName: FunctionName,
		Name:         "High Availability",
		UpdateEvery:  1,
		Help:         "Members of the high availability groups configured on this Agent, with their role and takeover epoch",
		ResponseType: "table",
	}}
}

func New(deps Deps) funcapi.MethodHandler {
	return &handler{
		deps: deps,
		now:  time.Now,
	}
}

type handler struct {
	deps Deps
	now  func() time.Time
}

func (*handler) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) { return nil, nil }
func (*handler) Cleanup(context.Context)                                             {}

func (h *handler) Handle(ctx context.Context, method string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	if method != methodStatus {
		return funcapi.NotFoundResponse(method)
	}
	if ctx.Err() != nil {
		return funcapi.ErrorResponse(499, "High availability status request canceled")
	}
	groups := h.deps.Groups()
	// Read the clock after the snapshot, so no member's time in role is negative.
	now := h.now()
	rows := [][]any{}
	for _, group := range groups {
		for _, m := range group.Members {
			rows = append(rows, []any{
				group.Name + "/" + m.ID,
				group.Name,
				m.Name,
				m.ID,
				string(m.Role),
				m.Epoch,
				now.Sub(m.Since).Milliseconds(),
				m.Since.UnixMilli(),
			})
		}
	}
	cols := funcapi.Columns(columns(), func(c funcapi.ColumnMeta) funcapi.ColumnMeta { return c })
	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              "One row per member of every running group. A group that is not running is not listed.",
		Columns:           cols.BuildColumns(),
		Data:              rows,
		DefaultSortColumn: "Group",
	}
}

func columns() []funcapi.ColumnMeta {
	return []funcapi.ColumnMeta{
		{
			Name:      "Key",
			Tooltip:   "Group and member ID",
			Type:      funcapi.FieldTypeString,
			UniqueKey: true,
		},
		textColumn("Group", "High availability group, named after its job", true),
		textColumn("Member", "Host name of the member's Agent", true),
		textColumn("Member ID", "Unique ID of the member's Agent (its machine GUID)", false),
		textColumn("Role", "Role of the member in the group: active, pending or standby", true),
		{
			Name:      "Takeover Epoch",
			Tooltip:   "Epoch of the member's latest takeover of the active role; it only increases",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Sortable:  true,
			Transform: funcapi.FieldTransformNumber,
			Filter:    funcapi.FieldFilterRange,
		},
		{
			Name:      "Time In Role",
			Tooltip:   "How long the member has held its current role",
			Type:      funcapi.FieldTypeDuration,
			Units:     "milliseconds",
			Visible:   true,
			Sortable:  true,
			Transform: funcapi.FieldTransformDuration,
			Filter:    funcapi.FieldFilterRange,
		},
		{
			Name:      "Role Since",
			Tooltip:   "When the member entered its current role",
			Type:      funcapi.FieldTypeTimestamp,
			Sortable:  true,
			Transform: funcapi.FieldTransformDatetime,
		},
	}
}

func textColumn(name, tooltip string, visible bool) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:     name,
		Tooltip:  tooltip,
		Type:     funcapi.FieldTypeString,
		Visible:  visible,
		Sortable: true,
		Filter:   funcapi.FieldFilterMultiselect,
	}
}
