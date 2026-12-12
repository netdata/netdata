// SPDX-License-Identifier: GPL-3.0-or-later

package controlfunc

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

// A choice of a group that stopped after it was listed changes nothing.
func TestChoiceOfStoppedGroup(t *testing.T) {
	deps := &fakeDeps{running: []string{"pollers", "other"}}
	now := testNow
	h := newHandler(deps, &now)
	choice := choiceOf(t, list(t, h, methodResume), "pollers")

	deps.running = []string{"other"}
	assert.Equal(t, 404, h.HandleRaw(context.Background(), dashboard(methodResume, choice)).Status)
	assert.Empty(t, deps.applied)
}

// groupSim is one group, pollers, of this Agent's member and one peer, with the control results the group runtime
// gives: an applied request changes the member's role and when it took it, a repeated one changes nothing.
type groupSim struct {
	local, peer status.MemberState
	clock       time.Time
	applied     []status.Action
	// before, when set, runs once as a request reaches the group, before the group applies it.
	before func()
	// endErr, when set, is the caller's context error a request returns with once the group took it: the group still
	// applies it.
	endErr error
}

func newGroupSim() *groupSim {
	return &groupSim{
		local: status.MemberState{
			Member: status.Member{ID: "a"},
			Local:  true,
			Role:   status.RoleStandby,
			Epoch:  1,
			Since:  testNow,
		},
		peer: status.MemberState{
			Member: status.Member{ID: "b"},
			Role:   status.RoleActive,
			Epoch:  2,
			Since:  testNow,
		},
		clock: testNow,
	}
}

func (s *groupSim) Groups() []status.Group {
	return []status.Group{{
		Name:    "pollers",
		Members: []status.MemberState{s.local, s.peer},
	}}
}

func (s *groupSim) tick() time.Time {
	s.clock = s.clock.Add(time.Millisecond)
	return s.clock
}

func (s *groupSim) Control(_ context.Context, group string, action status.Action) (status.ControlResult, error) {
	if group != "pollers" {
		return status.ControlResult{}, status.ErrNotRunning
	}
	if before := s.before; before != nil {
		s.before = nil
		before()
	}
	var result string
	switch {
	case action == status.ActionStandby && s.local.Role == status.RoleForcedStandby:
		result = "already in forced standby"
	case action == status.ActionStandby:
		s.local.Role, s.local.Since, result = status.RoleForcedStandby, s.tick(), "forced standby"
	case action == status.ActionResume && s.local.Role != status.RoleForcedStandby:
		result = "not in forced standby"
	case action == status.ActionResume:
		s.local.Role, s.local.Since, result = status.RoleStandby, s.tick(), "resumed: standby"
	case s.local.Role == status.RoleActive:
		result = "already active"
	default:
		s.local.Role, s.local.Epoch, s.local.Since = status.RoleActive, max(s.local.Epoch, s.peer.Epoch)+1, s.tick()
		s.peer.Role, s.peer.Since, result = status.RoleStandby, s.tick(), "active"
	}
	changed := !strings.HasPrefix(result, "already") && !strings.HasPrefix(result, "not")
	if changed {
		s.applied = append(s.applied, action)
	}
	if s.endErr != nil {
		return status.ControlResult{}, s.endErr
	}
	return status.ControlResult{
		Role:    s.local.Role,
		Epoch:   s.local.Epoch,
		Result:  result,
		Changed: changed,
	}, nil
}

// peerTakeover is the peer taking the active role over from this member.
func (s *groupSim) peerTakeover() {
	s.peer.Role, s.peer.Epoch, s.peer.Since = status.RoleActive, max(s.local.Epoch, s.peer.Epoch)+1, s.tick()
	s.local.Role, s.local.Since = status.RoleStandby, s.tick()
}

// alreadyApplied is the answer to a re-sent choice of pollers that applied result at testNow.
func alreadyApplied(result string) string {
	return result + ", applied at 2026-12-12 10:00:30 UTC; choose pollers again to repeat it"
}

// The dashboard re-sends its request on every refresh. A choice applies once: re-sent after it applied, it answers what
// it did and changes nothing; after this member changed for any other reason, the same request changes nothing and
// says to choose again. A choice whose request changed nothing stays valid while this member does not change. A
// re-sent request that changes nothing shows the member's current role.
func TestDashboardChoiceAppliesOnce(t *testing.T) {
	t.Run("takeover, then a peer's takeover", func(t *testing.T) {
		sim := newGroupSim()
		now := testNow
		h := newHandler(sim, &now)
		req := dashboard(methodTakeover, choiceOf(t, list(t, h, methodTakeover), "pollers"))

		assert.Equal(t, []any{"pollers", "active", uint64(3), "active"},
			row(t, h.HandleRaw(context.Background(), req), "pollers"))
		now = testNow.Add(time.Second)
		assert.Equal(t, []any{"pollers", "active", uint64(3), alreadyApplied("active")},
			row(t, h.HandleRaw(context.Background(), req), "pollers"))

		sim.peerTakeover()
		for range 3 {
			assert.Equal(t, []any{"pollers", "standby", uint64(3), alreadyApplied("active")},
				row(t, h.HandleRaw(context.Background(), req), "pollers"))
		}
		assert.Equal(t, []status.Action{status.ActionTakeover}, sim.applied)
		assert.Equal(t, status.RoleStandby, sim.local.Role)
		assert.Equal(t, uint64(4), sim.peer.Epoch, "the peer keeps the active role")
	})
	t.Run("standby, then a resume elsewhere", func(t *testing.T) {
		sim := newGroupSim()
		now := testNow
		h := newHandler(sim, &now)
		standby := dashboard(methodStandby, choiceOf(t, list(t, h, methodStandby), "pollers"))

		assert.Equal(t, "forced standby", row(t, h.HandleRaw(context.Background(), standby), "pollers")[3])
		resume := funcapi.RawMethodRequest{
			Method:      methodResume,
			Permissions: admin,
			Args:        []string{"group:pollers"},
		}
		assert.Equal(t, "resumed: standby", row(t, h.HandleRaw(context.Background(), resume), "pollers")[3])
		for range 3 {
			assert.Equal(t, []any{"pollers", "standby", uint64(1), alreadyApplied("forced standby")},
				row(t, h.HandleRaw(context.Background(), standby), "pollers"))
		}
		assert.Equal(t, []status.Action{status.ActionStandby, status.ActionResume}, sim.applied)
		assert.Equal(t, status.RoleStandby, sim.local.Role, "the member is not held again")
	})
	t.Run("peers changing do not make a choice out of date", func(t *testing.T) {
		sim := newGroupSim()
		now := testNow
		h := newHandler(sim, &now)
		req := dashboard(methodStandby, choiceOf(t, list(t, h, methodStandby), "pollers"))

		sim.peer.Membership, sim.peer.Address, sim.peer.Since = "failed", "10.0.0.2:7946", sim.tick()
		assert.Equal(t, "forced standby", row(t, h.HandleRaw(context.Background(), req), "pollers")[3])
		assert.Equal(t, []status.Action{status.ActionStandby}, sim.applied)
	})
	t.Run("a choice that changed nothing repeats", func(t *testing.T) {
		sim := newGroupSim()
		now := testNow
		h := newHandler(sim, &now)
		resume := dashboard(methodResume, choiceOf(t, list(t, h, methodResume), "pollers"))
		for range 3 {
			assert.Equal(t, "not in forced standby", row(t, h.HandleRaw(context.Background(), resume), "pollers")[3])
		}
		assert.Empty(t, sim.applied)

		// It applied nothing, so once this member changes it is out of date, not applied.
		sim.peerTakeover()
		assert.Equal(t, staleChoice, row(t, h.HandleRaw(context.Background(), resume), "pollers")[3])
		assert.Empty(t, sim.applied)
	})
	t.Run("a choice listed before a restart", func(t *testing.T) {
		sim := newGroupSim()
		now := testNow
		before := newHandler(sim, &now)
		req := dashboard(methodTakeover, choiceOf(t, list(t, before, methodTakeover), "pollers"))

		after := newHandler(sim, &now)
		assert.Equal(t, []any{"pollers", "standby", uint64(1), staleChoice},
			row(t, after.HandleRaw(context.Background(), req), "pollers"))
		assert.Empty(t, sim.applied)
	})
	t.Run("a choice restored later", func(t *testing.T) {
		sim := newGroupSim()
		now := testNow
		h := newHandler(sim, &now)
		req := dashboard(methodTakeover, choiceOf(t, list(t, h, methodTakeover), "pollers"))

		now = testNow.Add(2 * choiceWindow)
		assert.Equal(t, staleChoice, row(t, h.HandleRaw(context.Background(), req), "pollers")[3])
		assert.Empty(t, sim.applied)

		// Within the window after the one it was listed in, the choice still applies.
		now = testNow.Add(choiceWindow)
		assert.Equal(t, "active", row(t, h.HandleRaw(context.Background(), req), "pollers")[3])
	})
}

// outcomeUnknown is the answer to a re-sent choice of pollers whose request ended at testNow before the group
// answered.
func outcomeUnknown() string {
	return "outcome unknown: the request ended at 2026-12-12 10:00:30 UTC before the group answered, so it may have " +
		"applied; the role shown is current; check ha-status, or choose pollers again to repeat it"
}

// A chosen request is recorded from what the group says it did, never guessed from the choice afterwards.
func TestChoiceOutcome(t *testing.T) {
	for name, endErr := range map[string]error{
		"canceled":  context.Canceled,
		"timed out": context.DeadlineExceeded,
	} {
		t.Run("a request "+name+" after the group took it, which the group applies", func(t *testing.T) {
			sim := newGroupSim()
			now := testNow
			h := newHandler(sim, &now)
			choice := choiceOf(t, list(t, h, methodStandby), "pollers")
			req := dashboard(methodStandby, choice)

			sim.endErr = endErr
			assert.Contains(t, []int{499, 504}, h.HandleRaw(context.Background(), req).Status)
			sim.endErr = nil
			now = testNow.Add(time.Second)
			for range 2 {
				resp := h.HandleRaw(context.Background(), req)
				assert.Equal(t, []any{"pollers", "forced_standby", uint64(1), outcomeUnknown()}, row(t, resp, "pollers"))
				assert.Contains(t, options(t, resp), funcapi.ParamOption{ID: choice, Name: "pollers (outcome unknown)"})
			}
			assert.Equal(t, []status.Action{status.ActionStandby}, sim.applied, "applied once")
		})
	}
	t.Run("a canceled request the group did not take applies when re-sent", func(t *testing.T) {
		sim := newGroupSim()
		now := testNow
		h := newHandler(sim, &now)
		req := dashboard(methodStandby, choiceOf(t, list(t, h, methodStandby), "pollers"))

		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		assert.Equal(t, 499, h.HandleRaw(canceled, req).Status)
		assert.Equal(t, "forced standby", row(t, h.HandleRaw(context.Background(), req), "pollers")[3])
		assert.Equal(t, alreadyApplied("forced standby"), row(t, h.HandleRaw(context.Background(), req), "pollers")[3])
	})
	t.Run("a request that changed nothing as its choice goes out of date", func(t *testing.T) {
		sim := newGroupSim()
		now := testNow
		h := newHandler(sim, &now)
		choice := choiceOf(t, list(t, h, methodResume), "pollers")
		req := dashboard(methodResume, choice)

		// Checked in the last window the choice is good for; answered in the window after it.
		now = testNow.Add(choiceWindow)
		sim.before = func() { now = testNow.Add(2 * choiceWindow) }
		resp := h.HandleRaw(context.Background(), req)
		assert.Equal(t, "not in forced standby", row(t, resp, "pollers")[3])
		assert.Contains(t, options(t, resp), funcapi.ParamOption{ID: choice, Name: "pollers (out of date)"})
		assert.Equal(t, staleChoice, row(t, h.HandleRaw(context.Background(), req), "pollers")[3])
		assert.Empty(t, sim.applied)
	})
	t.Run("a choice of a later listing applies while an earlier one waits, which then times out", func(t *testing.T) {
		sim := newGroupSim()
		now := testNow
		h := newHandler(sim, &now)
		earlier := dashboard(methodStandby, choiceOf(t, list(t, h, methodStandby), "pollers"))
		now = testNow.Add(choiceWindow)
		later := dashboard(methodStandby, choiceOf(t, list(t, h, methodStandby), "pollers"))
		require.NotEqual(t, string(earlier.Payload), string(later.Payload))

		sim.before = func() {
			assert.Equal(t, "forced standby", row(t, h.HandleRaw(context.Background(), later), "pollers")[3])
			sim.endErr = context.DeadlineExceeded
		}
		assert.Equal(t, 504, h.HandleRaw(context.Background(), earlier).Status)
		sim.endErr = nil

		assert.Equal(t, "forced standby, applied at 2026-12-12 10:01:30 UTC; choose pollers again to repeat it",
			row(t, h.HandleRaw(context.Background(), later), "pollers")[3])
		assert.Equal(t, "outcome unknown: the request ended at 2026-12-12 10:01:30 UTC before the group answered, so "+
			"it may have applied; the role shown is current; check ha-status, or choose pollers again to repeat it",
			row(t, h.HandleRaw(context.Background(), earlier), "pollers")[3])
		assert.Equal(t, []status.Action{status.ActionStandby}, sim.applied)
	})
	t.Run("two identical requests at once", func(t *testing.T) {
		sim := newGroupSim()
		now := testNow
		h := newHandler(sim, &now)
		req := dashboard(methodStandby, choiceOf(t, list(t, h, methodStandby), "pollers"))

		// The second request passes the check before the first reaches the group, and applies first.
		sim.before = func() {
			assert.Equal(t, "forced standby", row(t, h.HandleRaw(context.Background(), req), "pollers")[3])
			now = testNow.Add(time.Second)
		}
		assert.Equal(t, "already in forced standby", row(t, h.HandleRaw(context.Background(), req), "pollers")[3])
		for range 2 {
			assert.Equal(t, alreadyApplied("forced standby"), row(t, h.HandleRaw(context.Background(), req), "pollers")[3])
		}
		assert.Equal(t, []status.Action{status.ActionStandby}, sim.applied)
	})
}

// options returns the group list of a response.
func options(t *testing.T, resp *funcapi.FunctionResponse) []funcapi.ParamOption {
	t.Helper()
	require.Equal(t, 200, resp.Status, resp.Message)
	require.Len(t, resp.RequiredParams, 1)
	return resp.RequiredParams[0].Options
}

// The dashboard keeps the chosen ID selected and draws it by the name the answer's group list gives it. The answer to
// a chosen request lists that ID: as the group's entry while it is the group's current choice, otherwise next to the
// group's fresh entry under a name saying it applied or is out of date. Other requests list the fresh entries only.
func TestChoiceStaysListed(t *testing.T) {
	none := funcapi.ParamOption{ID: noGroup, Name: "None", Default: true}

	t.Run("applied, then re-sent", func(t *testing.T) {
		sim := newGroupSim()
		now := testNow
		h := newHandler(sim, &now)
		choice := choiceOf(t, list(t, h, methodStandby), "pollers")
		req := dashboard(methodStandby, choice)

		resp := h.HandleRaw(context.Background(), req)
		assert.Equal(t, "forced standby", row(t, resp, "pollers")[3])
		applied := []funcapi.ParamOption{
			none,
			{ID: choiceOf(t, list(t, h, methodStandby), "pollers"), Name: "pollers"},
			{ID: choice, Name: "pollers (applied)"},
		}
		assert.NotEqual(t, choice, applied[1].ID)
		assert.Equal(t, applied, options(t, resp))
		assert.Equal(t, applied, options(t, h.HandleRaw(context.Background(), req)))

		// Neither the info request nor an API caller lists the choice.
		fresh := []funcapi.ParamOption{none, applied[1]}
		assert.Equal(t, fresh, options(t, list(t, h, methodStandby)))
		api := funcapi.RawMethodRequest{
			Method:      methodStandby,
			Permissions: admin,
			Args:        []string{"group:pollers"},
		}
		assert.Equal(t, fresh, options(t, h.HandleRaw(context.Background(), api)))
	})
	t.Run("out of date", func(t *testing.T) {
		sim := newGroupSim()
		now := testNow
		before := newHandler(sim, &now)
		choice := choiceOf(t, list(t, before, methodTakeover), "pollers")

		after := newHandler(sim, &now)
		assert.Equal(t, []funcapi.ParamOption{
			none,
			{ID: choiceOf(t, list(t, after, methodTakeover), "pollers"), Name: "pollers"},
			{ID: choice, Name: "pollers (out of date)"},
		}, options(t, after.HandleRaw(context.Background(), dashboard(methodTakeover, choice))))
	})
	t.Run("current", func(t *testing.T) {
		sim := newGroupSim()
		now := testNow
		h := newHandler(sim, &now)
		choice := choiceOf(t, list(t, h, methodResume), "pollers")
		req := dashboard(methodResume, choice)
		want := []funcapi.ParamOption{none, {ID: choice, Name: "pollers"}}

		assert.Equal(t, want, options(t, h.HandleRaw(context.Background(), req)))
		// In the next window the group's fresh entry has another ID; the choice listed before is still current.
		now = testNow.Add(choiceWindow)
		assert.NotEqual(t, choice, choiceOf(t, list(t, h, methodResume), "pollers"))
		assert.Equal(t, want, options(t, h.HandleRaw(context.Background(), req)))
		assert.Empty(t, sim.applied)
	})
}
