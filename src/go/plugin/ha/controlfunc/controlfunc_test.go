// SPDX-License-Identifier: GPL-3.0-or-later

package controlfunc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

const admin = "0x7b"

var testNow = time.Date(2026, 12, 12, 10, 0, 30, 0, time.UTC)

type fakeDeps struct {
	running []string
	// err, when set, is what Control returns for a running group.
	err     error
	applied []status.Action
}

func (d *fakeDeps) Groups() []status.Group {
	var groups []status.Group
	for _, name := range d.running {
		groups = append(groups, status.Group{
			Name: name,
			Members: []status.MemberState{{
				Local: true,
				Role:  status.RoleStandby,
				Epoch: 3,
			}},
		})
	}
	return groups
}

func (d *fakeDeps) Control(_ context.Context, group string, action status.Action) (status.ControlResult, error) {
	for _, name := range d.running {
		if name != group {
			continue
		}
		if d.err != nil {
			return status.ControlResult{}, d.err
		}
		d.applied = append(d.applied, action)
		return status.ControlResult{
			Role:   status.RoleForcedStandby,
			Epoch:  3,
			Result: "forced standby",
		}, nil
	}
	return status.ControlResult{}, status.ErrNotRunning
}

// newHandler returns a handler whose clock reads *now.
func newHandler(deps Deps, now *time.Time) *handler {
	h := New(deps).(*handler)
	h.now = func() time.Time { return *now }
	return h
}

// dashboard is the data request the Cloud dashboard sends with the group selector's choice.
func dashboard(method, choice string) funcapi.RawMethodRequest {
	return funcapi.RawMethodRequest{
		Method:      method,
		Permissions: admin,
		Payload:     []byte(`{"selections":{"group":["` + choice + `"]},"timeout":120000,"last":200}`),
	}
}

// choiceOf returns the ID of the group's entry in the group list of a response.
func choiceOf(t *testing.T, resp *funcapi.FunctionResponse, group string) string {
	t.Helper()
	require.Len(t, resp.RequiredParams, 1)
	for _, opt := range resp.RequiredParams[0].Options {
		if opt.Name == group {
			return opt.ID
		}
	}
	t.Fatalf("group %q is not offered", group)
	return ""
}

// list is the info request the dashboard sends when it opens a Function.
func list(t *testing.T, h *handler, method string) *funcapi.FunctionResponse {
	t.Helper()
	resp := h.HandleRaw(context.Background(), funcapi.RawMethodRequest{
		Method: method,
		Info:   true,
	})
	require.Equal(t, 200, resp.Status)
	return resp
}

func row(t *testing.T, resp *funcapi.FunctionResponse, group string) []any {
	t.Helper()
	require.Equal(t, 200, resp.Status, resp.Message)
	for _, r := range resp.Data.([][]any) {
		if r[0] == group {
			return r
		}
	}
	t.Fatalf("group %q has no row", group)
	return nil
}

func TestDeclarations(t *testing.T) {
	var names []string
	for _, d := range Declarations() {
		names = append(names, d.FunctionName)
		assert.True(t, d.RawRequest, d.FunctionName)
		assert.Empty(t, d.AcceptedParams, d.FunctionName)
		assert.Equal(t, []funcapi.ParamConfig{groupParam(nil)}, d.RequiredParams, d.FunctionName)
	}
	assert.Equal(t, []string{takeoverFunctionName, standbyFunctionName, resumeFunctionName}, names)
}

// The group list offers None, the default, then one choice per running group by name; with no running group, None
// only. A choice's ID is the group name and a token, and every response lists the groups running then.
func TestGroupList(t *testing.T) {
	deps := &fakeDeps{}
	now := testNow
	h := newHandler(deps, &now)

	resp := list(t, h, methodStandby)
	assert.Equal(t, [][]any{}, resp.Data)
	assert.Equal(t, []funcapi.ParamConfig{groupParam(nil)}, resp.RequiredParams)

	deps.running = []string{"pollers", "other"}
	resp = list(t, h, methodStandby)
	require.Len(t, resp.RequiredParams, 1)
	p := resp.RequiredParams[0]
	assert.Equal(t, paramGroup, p.ID)
	assert.Equal(t, funcapi.ParamSelect, p.Selection)
	var names []string
	for _, opt := range p.Options {
		names = append(names, opt.Name)
		if opt.ID != noGroup {
			assert.True(t, strings.HasPrefix(opt.ID, opt.Name+":"), opt.ID)
			assert.False(t, opt.Default, opt.ID)
		}
	}
	assert.Equal(t, []string{"None", "other", "pollers"}, names)
	assert.Equal(t, funcapi.ParamOption{ID: noGroup, Name: "None", Default: true}, p.Options[0])

	// A choice belongs to its Function: the same group's choice in another Function differs.
	assert.NotEqual(t, choiceOf(t, resp, "pollers"), choiceOf(t, list(t, h, methodTakeover), "pollers"))
}

// Only an admin data request naming a running group changes it; every other request changes nothing. The named
// group's row shows the state the request left.
func TestHandleRaw(t *testing.T) {
	request := func(method, permissions string, args ...string) funcapi.RawMethodRequest {
		return funcapi.RawMethodRequest{
			Method:      method,
			Permissions: permissions,
			Args:        args,
		}
	}
	listed := [][]any{{"other", "standby", uint64(3), ""}, {"pollers", "standby", uint64(3), ""}}
	applied := [][]any{
		{"other", "standby", uint64(3), ""},
		{"pollers", "forced_standby", uint64(3), "forced standby"},
	}
	tests := map[string]struct {
		req funcapi.RawMethodRequest
		// payload, when set, replaces the request's payload; {choice} is the current choice of pollers.
		payload     string
		controlErr  error
		wantStatus  int
		wantApplied []status.Action
		wantRows    [][]any
	}{
		"info": {
			req: funcapi.RawMethodRequest{
				Method: methodStandby,
				Info:   true,
				Args:   []string{"group:pollers"},
			},
			wantStatus: 200,
			wantRows:   listed,
		},
		"no group lists the groups": {
			req:        request(methodResume, admin),
			wantStatus: 200,
			wantRows:   listed,
		},
		"None lists the groups": {
			req:        request(methodTakeover, admin, "group:"+noGroup),
			wantStatus: 200,
			wantRows:   listed,
		},
		"the dashboard's default request changes nothing": {
			req:        dashboard(methodTakeover, noGroup),
			wantStatus: 200,
			wantRows:   listed,
		},
		"the dashboard's choice is applied": {
			req:         dashboard(methodStandby, ""),
			payload:     `{"selections":{"group":["{choice}"]},"timeout":120000,"last":200}`,
			wantStatus:  200,
			wantApplied: []status.Action{status.ActionStandby},
			wantRows:    applied,
		},
		"the Cloud table's request fields and filters carry no input": {
			req: dashboard(methodStandby, ""),
			payload: `{"selections":{"group":["{choice}"],"Role":["standby"],"Group":["pollers"],` +
				`"Takeover Epoch":["3"],"Result":[""]},"query":"poll","timeout":10,"last":200,` +
				`"_auxiliary":{"source":"table"}}`,
			wantStatus:  200,
			wantApplied: []status.Action{status.ActionStandby},
			wantRows:    applied,
		},
		"the dashboard's search term alone changes nothing": {
			req:        dashboard(methodStandby, ""),
			payload:    `{"selections":{"group":[":none"]},"query":"poll","timeout":10,"last":200}`,
			wantStatus: 200,
			wantRows:   listed,
		},
		"a selection that is not a column filter is refused": {
			req:        dashboard(methodStandby, ""),
			payload:    `{"selections":{"group":["{choice}"],"grp":["pollers"]}}`,
			wantStatus: 400,
		},
		"an unknown payload field is refused": {
			req:        dashboard(methodStandby, ""),
			payload:    `{"selections":{"group":["{choice}"]},"Role":"standby"}`,
			wantStatus: 400,
		},
		"a group name selected without a choice is refused": {
			req:        dashboard(methodStandby, "pollers"),
			wantStatus: 400,
		},
		"a top-level group names it directly": {
			req: funcapi.RawMethodRequest{
				Method:      methodStandby,
				Permissions: admin,
				Payload:     []byte(`{"group":"pollers"}`),
			},
			wantStatus:  200,
			wantApplied: []status.Action{status.ActionStandby},
			wantRows:    applied,
		},
		"an argument names the group directly over a selection": {
			req: funcapi.RawMethodRequest{
				Method:      methodStandby,
				Permissions: admin,
				Args:        []string{"group:pollers"},
				Payload:     []byte(`{"selections":{"group":["other"]}}`),
			},
			wantStatus:  200,
			wantApplied: []status.Action{status.ActionStandby},
			wantRows:    applied,
		},
		"a misspelled argument is refused": {
			req:        request(methodStandby, admin, "grp:pollers"),
			wantStatus: 400,
		},
		"a column name as an argument is refused": {
			req:        request(methodStandby, admin, "Group:pollers"),
			wantStatus: 400,
		},
		"a search term as an argument is refused": {
			req:        request(methodStandby, admin, "group:pollers", "query:pollers"),
			wantStatus: 400,
		},
		"member access is refused": {
			req:        request(methodStandby, "0x3", "group:pollers"),
			wantStatus: 403,
		},
		"member access is refused before a choice is read": {
			req: funcapi.RawMethodRequest{
				Method:      methodStandby,
				Permissions: "0x3",
			},
			payload:    `{"selections":{"group":["{choice}"]}}`,
			wantStatus: 403,
		},
		"missing permissions are refused": {
			req:        request(methodTakeover, "", "group:pollers"),
			wantStatus: 403,
		},
		"empty group": {
			req:        request(methodStandby, admin, "group:"),
			wantStatus: 400,
		},
		"unknown group": {
			req:        request(methodStandby, admin, "group:missing"),
			wantStatus: 404,
		},
		"unknown method": {
			req:        request("other", admin, "group:pollers"),
			wantStatus: 404,
		},
		"standby": {
			req:         request(methodStandby, admin, "group:pollers"),
			wantStatus:  200,
			wantApplied: []status.Action{status.ActionStandby},
			wantRows:    applied,
		},
		"resume": {
			req:         request(methodResume, admin, "group:pollers"),
			wantStatus:  200,
			wantApplied: []status.Action{status.ActionResume},
			wantRows:    applied,
		},
		"takeover": {
			req:         request(methodTakeover, admin, "group:pollers"),
			wantStatus:  200,
			wantApplied: []status.Action{status.ActionTakeover},
			wantRows:    applied,
		},
		"the group stops first": {
			req:        request(methodStandby, admin, "group:pollers"),
			controlErr: status.ErrStopped,
			wantStatus: 503,
		},
		"the caller's deadline ends first": {
			req:        request(methodStandby, admin, "group:pollers"),
			controlErr: context.DeadlineExceeded,
			wantStatus: 504,
		},
		"the caller cancels first": {
			req:        request(methodStandby, admin, "group:pollers"),
			controlErr: context.Canceled,
			wantStatus: 499,
		},
		"the save fails": {
			req:        request(methodStandby, admin, "group:pollers"),
			controlErr: errors.New("write group state: disk full"),
			wantStatus: 500,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			deps := &fakeDeps{
				running: []string{"pollers", "other"},
				err:     tc.controlErr,
			}
			now := testNow
			h := newHandler(deps, &now)
			req := tc.req
			if tc.payload != "" {
				choice := choiceOf(t, list(t, h, req.Method), "pollers")
				req.Payload = []byte(strings.ReplaceAll(tc.payload, "{choice}", choice))
			}
			resp := h.HandleRaw(context.Background(), req)

			assert.Equal(t, tc.wantStatus, resp.Status, resp.Message)
			assert.Equal(t, tc.wantApplied, deps.applied)
			if resp.Status == 200 {
				rows, ok := resp.Data.([][]any)
				require.True(t, ok)
				assert.Equal(t, tc.wantRows, rows)
			}
		})
	}
}
