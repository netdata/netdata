// SPDX-License-Identifier: GPL-3.0-or-later

// Package controlfunc serves the high availability operator Functions: a takeover that makes this Agent's member the
// active member of one running group, and a forced standby that holds the member out of the group until it is
// resumed.
package controlfunc

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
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
	// appliedEntry and staleEntry name a request's choice in the group list once it is no longer the group's current
	// choice, after the group's name, so the dashboard shows the choice it keeps selected by a name and not by its ID.
	appliedEntry = " (applied)"
	staleEntry   = " (out of date)"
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
		"nothing and lists the running groups. A group chosen in the list applies the request once: re-sent as the " +
		"page refreshes, the same choice changes nothing more and answers what it did. A choice is good for a " +
		"minute or two, while this Agent's role in the group stays as listed; choose the group again to repeat the " +
		"request."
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
		deps:    deps,
		key:     rand.Text(),
		now:     time.Now,
		applied: make(map[appliedKey]appliedChoice),
	}
}

type handler struct {
	deps Deps
	// key signs the choices this process lists, so a choice listed before a restart never matches.
	key string
	now func() time.Time

	mu sync.Mutex
	// applied is the last choice of each Function and group that changed the group, so its re-sent request answers
	// what it did. It is lost on a restart, after which the re-sent request is answered as out of date.
	applied map[appliedKey]appliedChoice
}

type appliedKey struct{ method, group string }

type appliedChoice struct {
	id     string
	result string
	at     time.Time
}

// answer is the row of the group a request named and the group list's entry for the request's own choice.
type answer struct {
	group  string
	role   status.Role
	epoch  uint64
	result string
	// choice is the request's choice as the group list offers it, because the dashboard keeps it selected: named after
	// the group, it is the group's current choice and the group's entry takes its ID; otherwise it is listed after the
	// group's entry. Empty when the request named no choice.
	choice funcapi.ParamOption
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
		return h.table(m, answer{})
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
		return h.table(m, answer{})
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
		return h.table(m, answer{})
	}
	group := value
	if in.chosen() {
		name, _, ok := strings.Cut(value, ":")
		if !ok {
			return funcapi.ErrorResponse(400, "the group selection takes a choice of the group list; name a group "+
				"directly with group:<name>")
		}
		group = name
		g, running := findGroup(h.deps.Groups(), group)
		if !running {
			return funcapi.ErrorResponse(404, "group %q is not running on this Agent", group)
		}
		if !h.validChoice(m, g, value) {
			return h.table(m, h.notCurrent(m, g, value))
		}
	}
	res, err := h.deps.Control(ctx, group, m.action)
	switch {
	case err == nil:
		a := answer{
			group:  group,
			role:   res.Role,
			epoch:  res.Epoch,
			result: res.Result,
		}
		if in.chosen() {
			a.choice = h.recordApplied(m, group, value, res.Result)
		}
		return h.table(m, a)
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

// requestSources records where a request's inputs came from: key:value arguments are an API caller's, the payload's
// selections are the dashboard's choices and filters.
type requestSources struct {
	args       []string
	selections []string
}

func sources(req funcapi.RawMethodRequest) requestSources {
	var in requestSources
	for _, arg := range req.Args {
		if sep := strings.IndexAny(arg, ":="); sep >= 0 {
			in.args = append(in.args, arg[:sep])
		}
	}
	// ParseRawParams has accepted the payload, so it is empty or a JSON object.
	var payload struct {
		Selections map[string]json.RawMessage `json:"selections"`
	}
	if json.Unmarshal(req.Payload, &payload) == nil {
		for name := range payload.Selections {
			in.selections = append(in.selections, name)
		}
	}
	return in
}

// chosen reports whether the request names its group by a choice of the dashboard's group list: the group comes from
// the payload's selections and no argument names one. ParseRawParams takes it from the same place.
func (in requestSources) chosen() bool {
	return !slices.Contains(in.args, paramGroup) && slices.Contains(in.selections, paramGroup)
}

// unsupported returns the first input that is not the group, a field of the Cloud UI table's request, or one of its
// filters (the search term, the column filters), which the dashboard applies itself. An argument other than the group
// and a blank search term is refused, so a misspelled argument is refused instead of changing nothing.
func (in requestSources) unsupported(params funcapi.RawParams) (string, bool) {
	for _, name := range params.Names() {
		switch {
		case name == paramGroup:
			continue
		case slices.Contains(in.args, name):
			if value, err := params.Text(name); name == funcapi.ParamQuery && err == nil &&
				strings.TrimSpace(value) == "" {
				continue
			}
		case slices.Contains(transportFields, name), name == funcapi.ParamQuery:
			continue
		case slices.Contains(in.selections, name) && slices.ContainsFunc(columns(), func(c funcapi.ColumnMeta) bool {
			return c.Name == name
		}):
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

// choices are the group list's entries for the running groups, by name.
func (h *handler) choices(m method, groups []status.Group) []funcapi.ParamOption {
	window := h.now().UnixNano() / int64(choiceWindow)
	options := make([]funcapi.ParamOption, 0, len(groups))
	for _, g := range groups {
		options = append(options, funcapi.ParamOption{
			ID:   h.choice(m, g, window),
			Name: g.Name,
		})
	}
	slices.SortFunc(options, func(a, b funcapi.ParamOption) int { return strings.Compare(a.Name, b.Name) })
	return options
}

// choice is the ID of a group's entry in the group list: the group name and a token of the request, the group, the
// state of this Agent's member in it and the time window. Every request changes only this member, and anything that
// makes a listed request out of date changes this member too: an applied request, a step-down after another member's
// takeover, a hold or a resume through another request. The state includes when the member took its role, so the
// token changes even when the role returns to what it was; peers joining or leaving do not change it. The token is a
// MAC under the process's key: it shows nothing, and an ID never names a group directly.
func (h *handler) choice(m method, g status.Group, window int64) string {
	mac := hmac.New(sha256.New, []byte(h.key))
	_, _ = fmt.Fprintf(mac, "%q %q %d\n", m.id, g.Name, window)
	for _, member := range g.Members {
		if member.Local {
			_, _ = fmt.Fprintf(mac, "%q %q %q %d %d\n", member.ID, member.Membership, member.Role, member.Epoch,
				member.Since.UnixNano())
		}
	}
	return g.Name + ":" + hex.EncodeToString(mac.Sum(nil)[:16])
}

// validChoice reports whether id is the group's current choice, listed in this time window or the previous one.
// The group can still change between this check and the request reaching it; the next re-sent request then changes
// nothing.
func (h *handler) validChoice(m method, g status.Group, id string) bool {
	window := h.now().UnixNano() / int64(choiceWindow)
	return hmac.Equal([]byte(id), []byte(h.choice(m, g, window))) ||
		hmac.Equal([]byte(id), []byte(h.choice(m, g, window-1)))
}

// recordApplied remembers a chosen request that changed the group: once its choice no longer matches, the re-sent
// request answers this result instead of "out of date". A request that changed nothing leaves its choice valid, so its
// re-sent request keeps answering the same. It returns the choice as the answer's group list offers it.
func (h *handler) recordApplied(m method, group, id, result string) funcapi.ParamOption {
	g, running := findGroup(h.deps.Groups(), group)
	if running && h.validChoice(m, g, id) {
		return funcapi.ParamOption{ID: id, Name: group}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.applied[appliedKey{m.id, group}] = appliedChoice{id: id, result: result, at: h.now()}
	return funcapi.ParamOption{ID: id, Name: group + appliedEntry}
}

// notCurrent answers a chosen request whose choice is not the group's current one, changing nothing: a re-sent choice
// that was applied answers what it did and when, any other is out of date. The row shows the member's current role.
func (h *handler) notCurrent(m method, g status.Group, id string) answer {
	role, epoch := localRole(g)
	a := answer{
		group:  g.Name,
		role:   status.Role(role),
		epoch:  epoch,
		result: staleChoice,
		choice: funcapi.ParamOption{ID: id, Name: g.Name + staleEntry},
	}
	h.mu.Lock()
	applied, ok := h.applied[appliedKey{m.id, g.Name}]
	h.mu.Unlock()
	if ok && hmac.Equal([]byte(applied.id), []byte(id)) {
		a.result = fmt.Sprintf("%s, applied at %s; choose %s again to repeat it", applied.result,
			applied.at.UTC().Format(time.DateTime+" UTC"), g.Name)
		a.choice.Name = g.Name + appliedEntry
	}
	return a
}

func findGroup(groups []status.Group, name string) (status.Group, bool) {
	i := slices.IndexFunc(groups, func(g status.Group) bool { return g.Name == name })
	if i < 0 {
		return status.Group{}, false
	}
	return groups[i], true
}

// localRole returns the local member's role and epoch in the group.
func localRole(g status.Group) (string, uint64) {
	for _, member := range g.Members {
		if member.Local {
			return string(member.Role), member.Epoch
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
// group's row shows the answer's state and result; the other rows show their current state.
func (h *handler) table(m method, a answer) *funcapi.FunctionResponse {
	groups := h.deps.Groups()
	rows := [][]any{}
	for _, g := range groups {
		if g.Name == a.group {
			continue
		}
		role, epoch := localRole(g)
		rows = append(rows, []any{g.Name, role, epoch, ""})
	}
	if a.group != "" {
		rows = append(rows, []any{a.group, string(a.role), a.epoch, a.result})
	}
	slices.SortFunc(rows, func(a, b []any) int { return strings.Compare(a[0].(string), b[0].(string)) })
	cols := funcapi.Columns(columns(), func(c funcapi.ColumnMeta) funcapi.ColumnMeta { return c })
	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              m.help,
		Columns:           cols.BuildColumns(),
		Data:              rows,
		DefaultSortColumn: "Group",
		RequiredParams:    []funcapi.ParamConfig{groupParam(withChoice(h.choices(m, groups), a))},
	}
}

// withChoice adds the request's own choice to the group list's entries, so the dashboard finds the choice it keeps
// selected there.
func withChoice(options []funcapi.ParamOption, a answer) []funcapi.ParamOption {
	if a.choice.ID == "" {
		return options
	}
	i := slices.IndexFunc(options, func(o funcapi.ParamOption) bool { return o.Name == a.group })
	switch {
	case i < 0:
		return append(options, a.choice)
	case a.choice.Name == a.group:
		options[i].ID = a.choice.ID
		return options
	default:
		return slices.Insert(options, i+1, a.choice)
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
