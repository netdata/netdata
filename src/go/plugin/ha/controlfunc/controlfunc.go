// SPDX-License-Identifier: GPL-3.0-or-later

// Package controlfunc serves the high availability operator Functions: a takeover that makes this Agent's member the
// active member of one running group, and a forced standby that holds the member out of the group until it is
// resumed.
package controlfunc

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

const (
	methodTakeover = "takeover"
	methodStandby  = "standby"
	methodResume   = "resume"
	paramGroup     = "group"
	// noGroup is the group selector's default choice: it names no group, so opening a Function in the dashboard
	// changes nothing. Job names never contain ':', so no group has this ID.
	noGroup = ":none"
	// adminAccess is HTTP_ACCESS_MAP_OLD_ADMIN from src/libnetdata/user-auth/http-access.h: member access plus viewing
	// and editing Agent configuration. Only callers holding every bit may change a member's role.
	adminAccess uint64 = 0x7b
)

// Public names of the Functions, next to the status Function.
const (
	TakeoverFunctionName = "ha-takeover"
	StandbyFunctionName  = "ha-standby"
	ResumeFunctionName   = "ha-resume"
)

const (
	accessAndListing = " Requires permission to edit the Agent's configuration. The default choice, None, changes " +
		"nothing and lists the running groups."
	renewal = " Collection plugins learn the new answer at their next renewal, within 5 s by default; ha-status " +
		"shows the effect."
)

// method is one operator Function.
type method struct {
	id, functionName, name, help string
	action                       status.Action
	canceled                     string
}

var methods = []method{
	{
		id:           methodTakeover,
		functionName: TakeoverFunctionName,
		name:         "High Availability Takeover",
		help: "Makes this Agent the active member of the chosen high availability group (group:<name>). The member " +
			"takes over with a takeover epoch above every epoch it has seen, and the previous active member steps " +
			"down when it sees it; both collect until then. It also ends a forced standby on this member." +
			renewal + accessAndListing,
		action:   status.ActionTakeover,
		canceled: "High availability takeover request canceled",
	},
	{
		id:           methodStandby,
		functionName: StandbyFunctionName,
		name:         "High Availability Forced Standby",
		help: "Holds this Agent's member of the chosen high availability group in forced standby (group:<name>). The " +
			"member gives up the active role and every unit it collects, and takes no part in the election until " +
			"ha-resume or ha-takeover; the hold survives restarts. Peers take over after their hold-down, so for a " +
			"planned handover run ha-takeover on the target member first." + renewal + accessAndListing,
		action:   status.ActionStandby,
		canceled: "High availability forced standby request canceled",
	},
	{
		id:           methodResume,
		functionName: ResumeFunctionName,
		name:         "High Availability Resume",
		help: "Ends a forced standby in the chosen high availability group (group:<name>). The member becomes " +
			"standby when it sees an active member; otherwise it waits the hold-down from now and takes part in the " +
			"election, which it can win by its takeover epoch. It never takes the active role at once: use " +
			"ha-takeover for that. A group removed while held keeps its hold and starts held when it is added " +
			"again." + renewal + accessAndListing,
		action:   status.ActionResume,
		canceled: "High availability resume request canceled",
	},
}

func lookup(id string) (method, bool) {
	i := slices.IndexFunc(methods, func(m method) bool { return m.id == id })
	if i < 0 {
		return method{}, false
	}
	return methods[i], true
}

// Deps is what the Functions read and change.
type Deps interface {
	Groups() []status.Group
	// Control applies an operator request to the running group; see status.Registry.Control.
	Control(ctx context.Context, group string, action status.Action) (status.ControlResult, error)
}

func Declarations() []funcapi.FunctionConfig {
	decls := make([]funcapi.FunctionConfig, 0, len(methods))
	for _, m := range methods {
		decls = append(decls, funcapi.FunctionConfig{
			ID:             m.id,
			FunctionName:   m.functionName,
			Name:           m.name,
			Help:           m.help,
			ResponseType:   "table",
			RawRequest:     true,
			RequiredParams: []funcapi.ParamConfig{groupParam(nil)},
		})
	}
	return decls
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

// HandleRaw applies the request to the named group only for a data request with admin access that names a running
// group, and answers once the group applied it. Info, a request without a group or with the None choice, and every
// refused request change nothing.
func (h *handler) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	m, ok := lookup(req.Method)
	if !ok {
		return funcapi.NotFoundResponse(req.Method)
	}
	if ctx.Err() != nil {
		return funcapi.ErrorResponse(499, "%s", m.canceled)
	}
	if req.Info {
		return h.table(m, "", status.ControlResult{})
	}
	if !permitted(req.Permissions) {
		return funcapi.ErrorResponse(403, "permission to edit the Agent's configuration is required")
	}
	params, err := funcapi.ParseRawParams(req)
	if err != nil {
		return funcapi.ErrorResponse(400, "invalid payload: %v", err)
	}
	if name, ok := unsupportedParam(params); ok {
		return funcapi.ErrorResponse(400, "unsupported argument %q", name)
	}
	if !params.Has(paramGroup) {
		return h.table(m, "", status.ControlResult{})
	}
	group, err := params.Text(paramGroup)
	if err != nil {
		return funcapi.ErrorResponse(400, "%v", err)
	}
	group = strings.TrimSpace(group)
	switch group {
	case "":
		return funcapi.ErrorResponse(400, "group is empty")
	case noGroup:
		return h.table(m, "", status.ControlResult{})
	}
	res, err := h.deps.Control(ctx, group, m.action)
	switch {
	case err == nil:
		return h.table(m, group, res)
	case errors.Is(err, status.ErrNotRunning):
		return funcapi.ErrorResponse(404, "group %q is not running on this Agent", group)
	case errors.Is(err, status.ErrStopped):
		return funcapi.ErrorResponse(503, "group %q stopped before the request was applied", group)
	case errors.Is(err, context.Canceled):
		return funcapi.ErrorResponse(499, "%s; it may still apply, check ha-status", m.canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return funcapi.ErrorResponse(504, "group %q did not apply the request in time; it may still apply, "+
			"check ha-status", group)
	default:
		return funcapi.ErrorResponse(500, "group %q: %v", group, err)
	}
}

// transportFields are the Cloud UI table's request fields that carry no input.
var transportFields = []string{"selections", "timeout", "last", "_auxiliary"}

// unsupportedParam returns the first input that is neither the group nor a field of the Cloud UI table's request, so a
// misspelled argument is refused instead of changing nothing.
func unsupportedParam(params funcapi.RawParams) (string, bool) {
	for _, name := range params.Names() {
		if name == paramGroup || slices.Contains(transportFields, name) {
			continue
		}
		if value, err := params.Text(name); name == funcapi.ParamQuery && err == nil && strings.TrimSpace(value) == "" {
			continue
		}
		return name, true
	}
	return "", false
}

func permitted(permissions string) bool {
	mask, err := strconv.ParseUint(permissions, 0, 64)
	return err == nil && mask&adminAccess == adminAccess
}

// groupParam is the group selector: None, the default, then the running groups by name.
func groupParam(groups []status.Group) funcapi.ParamConfig {
	options := []funcapi.ParamOption{{
		ID:      noGroup,
		Name:    "None",
		Default: true,
	}}
	for _, g := range groups {
		options = append(options, funcapi.ParamOption{
			ID:   g.Name,
			Name: g.Name,
		})
	}
	slices.SortFunc(options[1:], func(a, b funcapi.ParamOption) int { return strings.Compare(a.ID, b.ID) })
	return funcapi.ParamConfig{
		ID:        paramGroup,
		Name:      "Group",
		Help:      "High availability group to apply the request to; None changes nothing and lists the running groups",
		Selection: funcapi.ParamSelect,
		Options:   options,
	}
}

// table lists the running groups with the local member's role, and offers them in the group selector. The named
// group's row shows its state once the request was applied and the result; the other rows show their current state.
func (h *handler) table(m method, named string, res status.ControlResult) *funcapi.FunctionResponse {
	groups := h.deps.Groups()
	rows := [][]any{}
	for _, g := range groups {
		if g.Name == named {
			continue
		}
		var role string
		var epoch any
		for _, member := range g.Members {
			if member.Local {
				role, epoch = string(member.Role), member.Epoch
			}
		}
		rows = append(rows, []any{g.Name, role, epoch, ""})
	}
	if named != "" {
		rows = append(rows, []any{named, string(res.Role), res.Epoch, res.Result})
	}
	slices.SortFunc(rows, func(a, b []any) int { return strings.Compare(a[0].(string), b[0].(string)) })
	cols := funcapi.Columns(columns(), func(c funcapi.ColumnMeta) funcapi.ColumnMeta { return c })
	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              m.help,
		Columns:           cols.BuildColumns(),
		Data:              rows,
		DefaultSortColumn: "Group",
		RequiredParams:    []funcapi.ParamConfig{groupParam(groups)},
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
			Name: "Role",
			Tooltip: "Role of this Agent's member: active, pending, standby or forced_standby; for the group the " +
				"request named, once the request was applied",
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
