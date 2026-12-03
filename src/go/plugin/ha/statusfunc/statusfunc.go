// SPDX-License-Identifier: GPL-3.0-or-later

// Package statusfunc serves the high availability status Function: one row per
// member of every running group on this Agent, as the local member sees it.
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
		Help:         "Members of the high availability groups configured on this Agent, with their membership, role and takeover epoch",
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
			rows = append(rows, row(group.Name, m, now))
		}
	}
	cols := funcapi.Columns(columns(), func(c funcapi.ColumnMeta) funcapi.ColumnMeta { return c })
	return &funcapi.FunctionResponse{
		Status: 200,
		Help: "One row per member of every running group, as this Agent sees it: itself, every peer it knows and " +
			"every configured peer that matches no member it knows (never reached, forgotten after it departed, or " +
			"named by an address the member does not advertise). " +
			"A member is alive until it is declared failed. Two active members in one group are a split. A group " +
			"that is not running is not listed.",
		Columns:           cols.BuildColumns(),
		Data:              rows,
		DefaultSortColumn: "Group",
	}
}

func row(group string, m status.MemberState, now time.Time) []any {
	key := group + "/" + m.ID
	var epoch, timeInRole, since any
	if m.ID == "" {
		// A configured peer that matches no known member: no identity, nothing advertised.
		key = group + "/" + m.Address
	} else {
		epoch = m.Epoch
	}
	if !m.Since.IsZero() {
		timeInRole = now.Sub(m.Since).Milliseconds()
		since = m.Since.UnixMilli()
	}
	local := "no"
	if m.Local {
		local = "yes"
	}
	return []any{
		key,
		group,
		m.Name,
		m.ID,
		m.Address,
		local,
		string(m.Membership),
		string(m.Role),
		epoch,
		timeInRole,
		since,
		m.Status,
	}
}

func columns() []funcapi.ColumnMeta {
	return []funcapi.ColumnMeta{
		{
			Name:      "Key",
			Tooltip:   "Group and member ID, or group and address for a configured peer that matches no known member",
			Type:      funcapi.FieldTypeString,
			UniqueKey: true,
		},
		textColumn("Group", "High availability group, named after its job", true),
		textColumn("Member", "Host name of the member's Agent", true),
		textColumn("Member ID", "Unique ID of the member's Agent (its machine GUID)", false),
		textColumn("Address", "Peer address of the member, or the configured entry of a peer that matches no known "+
			"member", true),
		textColumn("Local", "yes for this Agent's own member", true),
		textColumn("Membership", "alive, failed or left. A silent member stays alive until it is declared failed, "+
			"at most the group's failure timeout after it went silent. A member that failed or left is listed for 30 "+
			"seconds, and up to a few failure timeouts longer while configured peers do not answer; then a configured peer is listed by its address as failed and any other "+
			"member is no longer listed. A configured peer that matches no known member is failed", true),
		textColumn("Role", "Role the member advertises: active, pending or standby; empty unless it is alive", true),
		{
			Name:      "Takeover Epoch",
			Tooltip:   "Epoch of the member's latest takeover of the active role, as it last advertised it; it only increases",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Sortable:  true,
			Transform: funcapi.FieldTransformNumber,
			Filter:    funcapi.FieldFilterRange,
		},
		{
			Name:      "Time In Role",
			Tooltip:   "How long the member has held its current role or, when it is not alive, its membership",
			Type:      funcapi.FieldTypeDuration,
			Units:     "milliseconds",
			Visible:   true,
			Sortable:  true,
			Transform: funcapi.FieldTransformDuration,
			Filter:    funcapi.FieldFilterRange,
		},
		{
			Name:      "Role Since",
			Tooltip:   "When the member entered its current role or, when it is not alive, its membership",
			Type:      funcapi.FieldTypeTimestamp,
			Sortable:  true,
			Transform: funcapi.FieldTransformDatetime,
		},
		textColumn("Status", "Network status of this Agent's member: no listener, listening, or the listener error", true),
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
