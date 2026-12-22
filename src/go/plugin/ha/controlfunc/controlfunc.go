// SPDX-License-Identifier: GPL-3.0-or-later

// Package controlfunc serves the high availability operator Functions, each applied to one running group: ha-takeover
// makes this Agent's member the active member, ha-standby holds the member in forced standby, and ha-resume ends the
// forced standby.
package controlfunc

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

const (
	methodTakeover = "takeover"
	methodStandby  = "standby"
	methodResume   = "resume"
	paramGroup     = "group"
	// noGroup is the group selector's default choice: it names no group, so opening a Function in the dashboard
	// changes nothing. Job names never contain ':', so no group has this ID, and the ID of a group's choice is the
	// group name, ':' and its token.
	noGroup = ":none"
	// choiceWindow is how long a listed choice stays valid at least: a choice is accepted in the window it was listed
	// in and the next one, so a selection restored later from a saved dashboard address changes nothing.
	choiceWindow = time.Minute
	staleChoice  = "not applied: this choice is out of date (this Agent's role in the group changed since the group " +
		"was listed, the plugin restarted, or the list is over a minute old); choose the group again to apply it"
	// appliedEntry, unknownEntry and staleEntry name a request's choice in the group list once it is no longer the
	// group's current choice, after the group's name, so the dashboard shows the choice it keeps selected by a name and
	// not by its ID.
	appliedEntry = " (applied)"
	unknownEntry = " (outcome unknown)"
	staleEntry   = " (out of date)"
	// adminAccess is HTTP_ACCESS_MAP_OLD_ADMIN from src/libnetdata/user-auth/http-access.h: member access plus viewing
	// and editing Agent configuration. Only callers holding every bit may change a member's role.
	adminAccess uint64 = 0x7b
)

// Public names of the Functions, next to the status Function.
const (
	takeoverFunctionName = "ha-takeover"
	standbyFunctionName  = "ha-standby"
	resumeFunctionName   = "ha-resume"
)

const (
	accessAndListing = " Requires permission to edit the Agent's configuration. The default choice, None, changes " +
		"nothing and lists the running groups. A group chosen in the list applies the request once: re-sent as the " +
		"page refreshes, the same choice changes nothing more and answers what it did. A choice is good for a " +
		"minute or two, while this Agent's role in the group stays as listed; choose the group again to repeat the " +
		"request."
	renewal = " Collection plugins check ownership at each renewal, every 5 s by default. If a unit's last " +
		"lease expires, the plugin may need another renewal to get the decision."
	plannedHandover = " For a planned handover, run ha-resume on the new member if it is in forced standby. " +
		"In the Units view of ha-status, wait for Candidates to list it for each unit you want to move. " +
		"Run ha-takeover on the new member. Before stopping the old member, verify that Owner shows the new " +
		"member for each unit and that each job produces fresh samples there."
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
		functionName: takeoverFunctionName,
		name:         "High Availability Takeover",
		help: "Makes this Agent the active member of the chosen high availability group (group:<name>). The member " +
			"takes over with a takeover epoch above every epoch it has seen, and the previous active member steps " +
			"down when it sees the change. The takeover also ends a forced standby on this member." +
			plannedHandover + renewal + accessAndListing,
		action:   status.ActionTakeover,
		canceled: "High availability takeover request canceled",
	},
	{
		id:           methodStandby,
		functionName: standbyFunctionName,
		name:         "High Availability Forced Standby",
		help: "Holds this Agent's member of the chosen high availability group in forced standby (group:<name>). The " +
			"member gives up the active role and all units the group coordinates. Jobs running without coordination " +
			"can still collect. The member takes no part in elections until ha-resume or ha-takeover, even across " +
			"restarts." + plannedHandover + renewal + accessAndListing,
		action:   status.ActionHold,
		canceled: "High availability forced standby request canceled",
	},
	{
		id:           methodResume,
		functionName: resumeFunctionName,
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

func methodByID(id string) (method, bool) {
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
		deps:     deps,
		key:      rand.Text(),
		now:      time.Now,
		outcomes: make(map[outcomeKey]outcomes),
	}
}

type handler struct {
	deps Deps
	// key signs the choices this process lists, so a choice listed before a restart never matches.
	key string
	now func() time.Time

	mu sync.Mutex
	// outcomes holds what the last chosen requests of each Function and group did, so a re-sent request answers it
	// once its choice is no longer current. They are lost on a restart, after which the re-sent request is answered
	// as out of date.
	outcomes map[outcomeKey]outcomes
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
	m, ok := methodByID(req.Method)
	if !ok {
		return funcapi.NotFoundResponse(req.Method)
	}
	if ctx.Err() != nil {
		return funcapi.ErrorResponse(499, "%s", m.canceled)
	}
	if req.Info {
		return h.table(m, namedRow{})
	}
	if !permitted(req.Permissions) {
		return funcapi.ErrorResponse(403, "permission to edit the Agent's configuration is required")
	}
	params, err := funcapi.ParseRawParams(req)
	if err != nil {
		return funcapi.ErrorResponse(400, "invalid payload: %v", err)
	}
	in := sources(req)
	if name, ok := in.unsupported(params); ok {
		return funcapi.ErrorResponse(400, "unsupported argument %q", name)
	}
	if !params.Has(paramGroup) {
		return h.table(m, namedRow{})
	}
	value, err := params.Text(paramGroup)
	if err != nil {
		return funcapi.ErrorResponse(400, "%v", err)
	}
	value = strings.TrimSpace(value)
	switch value {
	case "":
		return funcapi.ErrorResponse(400, "group is empty")
	case noGroup:
		return h.table(m, namedRow{})
	}
	group, resp := h.targetGroup(m, in, value)
	if resp != nil {
		return resp
	}
	res, err := h.deps.Control(ctx, group, m.action)
	if in.chosen() {
		switch {
		case err == nil && res.Changed:
			h.record(m, group, outcome{id: value, applied: true, result: res.Result, at: h.now()})
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			h.record(m, group, outcome{id: value, at: h.now()})
		}
	}
	if err != nil {
		return controlError(m, group, err)
	}
	named := namedRow{
		group:  group,
		role:   res.Role,
		epoch:  res.Epoch,
		result: res.Result,
	}
	if in.chosen() {
		named.choice = h.listed(m, group, value)
	}
	return h.table(m, named)
}

// targetGroup returns the group a request names. A dashboard choice names it with its token, which must still be
// current; otherwise it returns the response to send instead.
func (h *handler) targetGroup(m method, in requestSources, value string) (string, *funcapi.FunctionResponse) {
	if !in.chosen() {
		return value, nil
	}
	group, _, ok := strings.Cut(value, ":")
	if !ok {
		return "", funcapi.ErrorResponse(400, "the group selection takes a choice of the group list; name a group "+
			"directly with group:<name>")
	}
	g, running := findGroup(h.deps.Groups(), group)
	if !running {
		return "", funcapi.ErrorResponse(404, "group %q is not running on this Agent", group)
	}
	if !h.validChoice(m, g, value) {
		return "", h.table(m, h.notCurrent(m, g, value))
	}
	return group, nil
}

// controlError maps a failed control request to its response.
func controlError(m method, group string, err error) *funcapi.FunctionResponse {
	switch {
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
