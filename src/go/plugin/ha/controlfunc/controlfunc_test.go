// SPDX-License-Identifier: GPL-3.0-or-later

package controlfunc

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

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

func TestDeclarations(t *testing.T) {
	var names []string
	for _, d := range Declarations() {
		names = append(names, d.FunctionName)
		assert.True(t, d.RawRequest, d.FunctionName)
		assert.Equal(t, []string{paramGroup}, d.AcceptedParams, d.FunctionName)
	}
	assert.Equal(t, []string{TakeoverFunctionName, StandbyFunctionName, ResumeFunctionName}, names)
}

// Only an admin data request naming a running group changes it; every other request changes nothing. The named
// group's row shows the state the request left.
func TestHandleRaw(t *testing.T) {
	const admin = "0x7b"
	request := func(method, permissions string, args ...string) funcapi.RawMethodRequest {
		return funcapi.RawMethodRequest{
			Method:      method,
			Permissions: permissions,
			Args:        args,
		}
	}
	tests := map[string]struct {
		req         funcapi.RawMethodRequest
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
			wantRows:   [][]any{{"other", "standby", uint64(3), ""}, {"pollers", "standby", uint64(3), ""}},
		},
		"no group lists the groups": {
			req:        request(methodResume, admin),
			wantStatus: 200,
			wantRows:   [][]any{{"other", "standby", uint64(3), ""}, {"pollers", "standby", uint64(3), ""}},
		},
		"a misspelled argument is refused": {
			req:        request(methodStandby, admin, "grp:pollers"),
			wantStatus: 400,
		},
		"the Cloud table's request fields carry no input": {
			req: funcapi.RawMethodRequest{
				Method:      methodStandby,
				Permissions: admin,
				Payload: []byte(`{"selections":{"group":"pollers"},"query":"","timeout":10,"last":200,` +
					`"_auxiliary":{"source":"table"}}`),
			},
			wantStatus:  200,
			wantApplied: []status.Action{status.ActionStandby},
			wantRows: [][]any{
				{"other", "standby", uint64(3), ""},
				{"pollers", "forced_standby", uint64(3), "forced standby"},
			},
		},
		"a search term is refused": {
			req:        request(methodStandby, admin, "group:pollers", "query:pollers"),
			wantStatus: 400,
		},
		"member access is refused": {
			req:        request(methodStandby, "0x3", "group:pollers"),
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
			wantRows: [][]any{
				{"other", "standby", uint64(3), ""},
				{"pollers", "forced_standby", uint64(3), "forced standby"},
			},
		},
		"resume": {
			req:         request(methodResume, admin, "group:pollers"),
			wantStatus:  200,
			wantApplied: []status.Action{status.ActionResume},
			wantRows: [][]any{
				{"other", "standby", uint64(3), ""},
				{"pollers", "forced_standby", uint64(3), "forced standby"},
			},
		},
		"takeover": {
			req:         request(methodTakeover, admin, "group:pollers"),
			wantStatus:  200,
			wantApplied: []status.Action{status.ActionTakeover},
			wantRows: [][]any{
				{"other", "standby", uint64(3), ""},
				{"pollers", "forced_standby", uint64(3), "forced standby"},
			},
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
			resp := New(deps).(funcapi.RawMethodHandler).HandleRaw(context.Background(), tc.req)

			assert.Equal(t, tc.wantStatus, resp.Status)
			assert.Equal(t, tc.wantApplied, deps.applied)
			if resp.Status == 200 {
				rows, ok := resp.Data.([][]any)
				require.True(t, ok)
				assert.Equal(t, tc.wantRows, rows)
			}
		})
	}
}
