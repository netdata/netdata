// SPDX-License-Identifier: GPL-3.0-or-later

package controlfunc

import (
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

// namedRow is the row of the group a request named and the group list's entry for the request's own choice.
type namedRow struct {
	group  string
	role   status.Role
	epoch  uint64
	result string
	// choice is the request's choice as the group list offers it, because the dashboard keeps it selected: named after
	// the group, it is the group's current choice and the group's entry takes its ID; otherwise it is listed after the
	// group's entry. Empty when the request named no choice.
	choice funcapi.ParamOption
}

func findGroup(groups []status.Group, name string) (status.Group, bool) {
	i := slices.IndexFunc(groups, func(g status.Group) bool { return g.Name == name })
	if i < 0 {
		return status.Group{}, false
	}
	return groups[i], true
}

// localRole returns the local member's role and epoch in the group.
func localRole(g status.Group) (status.Role, uint64) {
	for _, member := range g.Members {
		if member.Local {
			return member.Role, member.Epoch
		}
	}
	return "", 0
}

// groupParam is the group selector: None, the default, then the choices.
func groupParam(choices []funcapi.ParamOption) funcapi.ParamConfig {
	options := append([]funcapi.ParamOption{{
		ID:      noGroup,
		Name:    "None",
		Default: true,
	}}, choices...)
	return funcapi.ParamConfig{
		ID:        paramGroup,
		Name:      "Target group",
		Help:      "High availability group to apply the request to; None changes nothing and lists the running groups",
		Selection: funcapi.ParamSelect,
		Options:   options,
	}
}

// table lists the running groups with the local member's role, and offers them in the group selector. The named
// group's row shows the answer's role and result; the other rows show their current role.
func (h *handler) table(m method, named namedRow) *funcapi.FunctionResponse {
	groups := h.deps.Groups()
	rows := [][]any{}
	for _, g := range groups {
		if g.Name == named.group {
			continue
		}
		role, epoch := localRole(g)
		rows = append(rows, []any{g.Name, string(role), epoch, ""})
	}
	if named.group != "" {
		rows = append(rows, []any{named.group, string(named.role), named.epoch, named.result})
	}
	slices.SortFunc(rows, func(a, b []any) int { return strings.Compare(a[0].(string), b[0].(string)) })
	cols := funcapi.Columns(columns(), func(c funcapi.ColumnMeta) funcapi.ColumnMeta { return c })
	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              m.help,
		Columns:           cols.BuildColumns(),
		Data:              rows,
		DefaultSortColumn: "Group",
		RequiredParams:    []funcapi.ParamConfig{groupParam(withChoice(h.choices(m, groups), named))},
	}
}

// withChoice adds the request's own choice to the group list's entries, so the dashboard finds the choice it keeps
// selected there.
func withChoice(options []funcapi.ParamOption, named namedRow) []funcapi.ParamOption {
	if named.choice.ID == "" {
		return options
	}
	i := slices.IndexFunc(options, func(o funcapi.ParamOption) bool { return o.Name == named.group })
	switch {
	case i < 0:
		return append(options, named.choice)
	case named.choice.Name == named.group:
		options[i].ID = named.choice.ID
		return options
	default:
		return slices.Insert(options, i+1, named.choice)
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
			Tooltip:  "Role of this Agent's member: active, pending, standby or forced_standby",
			Type:     funcapi.FieldTypeString,
			Visible:  true,
			Sortable: true,
			Filter:   funcapi.FieldFilterMultiselect,
		},
		{
			Name:      "Takeover Epoch",
			Tooltip:   "Epoch of this Agent's latest takeover in the group",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Sortable:  true,
			Transform: funcapi.FieldTransformNumber,
			Filter:    funcapi.FieldFilterRange,
		},
		{
			Name:     "Result",
			Tooltip:  "What the request did to the group it named",
			Type:     funcapi.FieldTypeString,
			Visible:  true,
			Sortable: true,
			Filter:   funcapi.FieldFilterMultiselect,
		},
	}
}
