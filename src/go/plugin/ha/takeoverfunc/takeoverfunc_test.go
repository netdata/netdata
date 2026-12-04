// SPDX-License-Identifier: GPL-3.0-or-later

package takeoverfunc

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

type fakeDeps struct {
	running  []string
	promoted []string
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

func (d *fakeDeps) Promote(group string) bool {
	for _, name := range d.running {
		if name == group {
			d.promoted = append(d.promoted, group)
			return true
		}
	}
	return false
}

// Only an admin data request naming a running group promotes it; every other request changes nothing.
func TestHandleRaw(t *testing.T) {
	const admin = "0x7b"
	tests := map[string]struct {
		req          funcapi.RawMethodRequest
		wantStatus   int
		wantPromoted []string
		wantResult   string
	}{
		"info": {
			req: funcapi.RawMethodRequest{
				Method:      methodTakeover,
				Info:        true,
				Permissions: admin,
				Args:        []string{"group:pollers"},
			},
			wantStatus: 200,
		},
		"no group lists the groups": {
			req: funcapi.RawMethodRequest{
				Method:      methodTakeover,
				Permissions: admin,
			},
			wantStatus: 200,
		},
		"member access is refused": {
			req: funcapi.RawMethodRequest{
				Method:      methodTakeover,
				Permissions: "0x3",
				Args:        []string{"group:pollers"},
			},
			wantStatus: 403,
		},
		"missing permissions are refused": {
			req: funcapi.RawMethodRequest{
				Method: methodTakeover,
				Args:   []string{"group:pollers"},
			},
			wantStatus: 403,
		},
		"empty group": {
			req: funcapi.RawMethodRequest{
				Method:      methodTakeover,
				Permissions: admin,
				Args:        []string{"group:"},
			},
			wantStatus: 400,
		},
		"unknown group": {
			req: funcapi.RawMethodRequest{
				Method:      methodTakeover,
				Permissions: admin,
				Args:        []string{"group:other"},
			},
			wantStatus: 404,
		},
		"running group": {
			req: funcapi.RawMethodRequest{
				Method:      methodTakeover,
				Permissions: admin,
				Args:        []string{"group:pollers"},
			},
			wantStatus:   200,
			wantPromoted: []string{"pollers"},
			wantResult:   "takeover requested",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			deps := &fakeDeps{running: []string{"pollers"}}
			resp := New(deps).(funcapi.RawMethodHandler).HandleRaw(context.Background(), tc.req)

			assert.Equal(t, tc.wantStatus, resp.Status)
			assert.Equal(t, tc.wantPromoted, deps.promoted)
			if resp.Status == 200 {
				rows, ok := resp.Data.([][]any)
				if assert.True(t, ok) && assert.Len(t, rows, 1) {
					assert.Equal(t, []any{"pollers", "standby", uint64(3), tc.wantResult}, rows[0])
				}
			}
		})
	}
}
