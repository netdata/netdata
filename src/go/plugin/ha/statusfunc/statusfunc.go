// SPDX-License-Identifier: GPL-3.0-or-later

// Package statusfunc serves the high availability status Function: one row per member, or per unit, of every running
// group on this Agent, as the local member sees it.
package statusfunc

import (
	"context"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

const (
	methodStatus = "status"
	paramView    = "view"
	viewMembers  = "members"
	viewUnits    = "units"
	// functionName is the public name. It is flat, so the UI lists it with the host's other system Functions.
	functionName = "ha-status"
)

// Deps is the status the Function reads.
type Deps interface {
	Groups() []status.Group
}

func Declarations() []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{{
		ID:             methodStatus,
		FunctionName:   functionName,
		Name:           "High Availability",
		UpdateEvery:    1,
		Help:           "Members of the high availability groups configured on this Agent, with their membership, role and takeover epoch, or the groups' units with one of their local jobs, owner and candidates",
		ResponseType:   "table",
		RequiredParams: params(),
	}}
}

func params() []funcapi.ParamConfig {
	return []funcapi.ParamConfig{{
		ID:        paramView,
		Name:      "View",
		Help:      "Members of each group, or the units any member of a group has, with their owner and candidates",
		Selection: funcapi.ParamSelect,
		Options: []funcapi.ParamOption{
			{ID: viewMembers, Name: "Members", Default: true},
			{ID: viewUnits, Name: "Units"},
		},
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

func (*handler) MethodParams(_ context.Context, method string) ([]funcapi.ParamConfig, error) {
	if method != methodStatus {
		return nil, nil
	}
	return params(), nil
}

func (*handler) Cleanup(context.Context) {}

func (h *handler) Handle(ctx context.Context, method string, params funcapi.ResolvedParams) *funcapi.FunctionResponse {
	if method != methodStatus {
		return funcapi.NotFoundResponse(method)
	}
	if ctx.Err() != nil {
		return funcapi.ErrorResponse(499, "High availability status request canceled")
	}
	if params.GetOne(paramView) == viewUnits {
		return h.units()
	}
	return h.members()
}

func (h *handler) members() *funcapi.FunctionResponse {
	groups := h.deps.Groups()
	// Read the clock after the snapshot, so no member's time in role is negative.
	now := h.now()
	rows := [][]any{}
	for _, group := range groups {
		for _, m := range group.Members {
			rows = append(rows, memberRow(group.Name, m, now))
		}
	}
	cols := funcapi.Columns(memberColumns(), func(c funcapi.ColumnMeta) funcapi.ColumnMeta { return c })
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

func memberRow(group string, m status.MemberRow, now time.Time) []any {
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

func (h *handler) units() *funcapi.FunctionResponse {
	rows := [][]any{}
	for _, group := range h.deps.Groups() {
		for _, u := range group.Units {
			rows = append(rows, unitRow(group.Name, u))
		}
	}
	cols := funcapi.Columns(unitColumns(), func(c funcapi.ColumnMeta) funcapi.ColumnMeta { return c })
	return &funcapi.FunctionResponse{
		Status: 200,
		Help: "One row per unit that this Agent's member or a peer it sees has in every running group: a target " +
			"that collection plugins coordinate through the group. Owner shows which member should collect the " +
			"unit. Its jobs may still be waiting for their next renewal. Candidates lists the members whose " +
			"plugins have it, except members in forced standby, so with one candidate no other " +
			"member can take it over. A unit has no owner while no active member is visible; for at most the failure " +
			"timeout when the active member lacks it, no member collects it and a peer's unit list has not arrived; " +
			"or when only members in forced standby have it. A member in forced standby lists its own units but its " +
			"peers do not see them. " +
			"Module and Job name one of the local jobs that hold the unit: of one plugin's jobs the job with the " +
			"smallest key, of several plugins' the one that renewed it last. They are empty for a unit only peers have.",
		Columns:           cols.BuildColumns(),
		Data:              rows,
		DefaultSortColumn: "Group",
	}
}

func unitRow(group string, u status.UnitRow) []any {
	names := make([]string, 0, len(u.Candidates))
	ids := make([]string, 0, len(u.Candidates))
	for _, m := range u.Candidates {
		names = append(names, memberName(m))
		ids = append(ids, m.ID)
	}
	return []any{
		group + "/" + u.ID,
		group,
		u.ID,
		u.Module,
		u.Job,
		memberName(u.Owner),
		u.Owner.ID,
		strings.Join(names, ", "),
		strings.Join(ids, ", "),
		len(u.Candidates),
	}
}

// memberName is a member's host name, or its ID while the name is not known.
func memberName(m status.Identity) string {
	if m.Name != "" {
		return m.Name
	}
	return m.ID
}

func unitColumns() []funcapi.ColumnMeta {
	return []funcapi.ColumnMeta{
		{
			Name:      "Key",
			Tooltip:   "Group and unit",
			Type:      funcapi.FieldTypeString,
			UniqueKey: true,
		},
		textColumn("Group", "High availability group, named after its job", true),
		textColumn("Unit", "Unit identifier the collection plugins report: one coordinated target", true),
		textColumn("Module", "Module of the local job named in Job; empty for a unit only peers have", true),
		textColumn("Job", "One of the local jobs that hold the unit: of one plugin's jobs the job with the smallest "+
			"key, of several plugins' the one that renewed it last; empty for a unit only peers have", true),
		textColumn("Owner", "Host name of the member assigned to collect the unit. Empty until an owner is chosen.", true),
		textColumn("Owner ID", "Unique ID of the owner's Agent (its machine GUID)", false),
		textColumn("Candidates", "Host names of the members whose plugins have the unit, except members in forced "+
			"standby", true),
		textColumn("Candidate IDs", "Unique IDs of the candidates' Agents", false),
		{
			Name: "Candidate Count",
			Tooltip: "Number of members whose plugins have the unit, except members in forced standby; 1 means no " +
				"other member can take it over",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Sortable:  true,
			Transform: funcapi.FieldTransformNumber,
			Filter:    funcapi.FieldFilterRange,
		},
	}
}

func memberColumns() []funcapi.ColumnMeta {
	return []funcapi.ColumnMeta{
		{
			Name:      "Key",
			Tooltip:   "Group and member ID, or group and address for a configured peer that matches no known member",
			Type:      funcapi.FieldTypeString,
			UniqueKey: true,
		},
		textColumn("Group", "High availability group, named after its job", true),
		textColumn("Member", "Host name of the member's Agent. For a configured peer that matches no known member, "+
			"the name last seen at its entry since the group started, if any", true),
		textColumn("Member ID", "Unique ID of the member's Agent (its machine GUID)", false),
		textColumn("Address", "Peer address of the member, or the configured entry of a peer that matches no known "+
			"member", true),
		textColumn("Local", "yes for this Agent's own member", true),
		textColumn("Membership", "alive, failed or left. A silent member stays alive until it is declared failed, "+
			"at most the group's failure timeout after it went silent. A member that failed or left is listed for 30 "+
			"seconds, and up to three failure timeouts longer; then a configured peer is listed by its entry as "+
			"failed and any other member is no longer listed. A configured peer that matches no known member is "+
			"failed", true),
		textColumn("Role", "Role the member advertises: active, pending, standby or forced_standby (held out of "+
			"the group by an operator); empty unless it is alive", true),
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
