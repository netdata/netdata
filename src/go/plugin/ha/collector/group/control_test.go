// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/ownersvc"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer/peertest"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

func TestAnswers(t *testing.T) {
	units := ownersvc.Units{
		Units: []ownersvc.Unit{{ID: "mine"}, {ID: "new"}, {ID: "only-here"}, {ID: "theirs"}},
	}
	decided := []decision.Unit{
		{ID: "mine", Owner: "a", Candidates: []string{"a", "b"}},
		{ID: "only-here", Candidates: []string{"a"}},
		{ID: "theirs", Owner: "b", Candidates: []string{"a", "b"}},
	}
	tests := map[string]struct {
		state decision.State
		want  map[string]ownership.Status
	}{
		"standby": {
			state: decision.StateStandby,
			// A unit the decision does not list yet gets no answer.
			want: map[string]ownership.Status{
				"mine":      ownership.StatusOwned,
				"only-here": ownership.StatusPending,
				"theirs":    ownership.StatusStandby,
			},
		},
		"forced standby answers every local unit STANDBY": {
			state: decision.StateForcedStandby,
			want: map[string]ownership.Status{
				"mine":      ownership.StatusStandby,
				"new":       ownership.StatusStandby,
				"only-here": ownership.StatusStandby,
				"theirs":    ownership.StatusStandby,
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			d := decision.Decision{
				Self: decision.Member{
					ID:    "a",
					State: tc.state,
				},
				Units: decided,
			}
			assert.Equal(t, tc.want, answers(d, units))
		})
	}
}

func control(t *testing.T, deps Dependencies, action status.Action) status.ControlResult {
	t.Helper()
	res, err := deps.Registry.Control(context.Background(), "pollers", action)
	require.NoError(t, err)
	return res
}

func readGroupState(t *testing.T, deps Dependencies) groupState {
	t.Helper()
	st, err := readState(statePath(deps.StateDir, "pollers"))
	require.NoError(t, err)
	return st
}

func writeGroupState(t *testing.T, deps Dependencies, st groupState) {
	t.Helper()
	_, err := storeState(deps.StateDir, "pollers", groupState{}, st, func(string) error { return nil })
	require.NoError(t, err)
}

func localRole(t *testing.T, c *Collector) (status.Role, uint64) {
	t.Helper()
	local, ok := c.localState()
	require.True(t, ok)
	return local.role, local.epoch
}

// A group without a listener can be held too: it then stays held across process starts instead of taking over, a
// resume waits the hold-down before it takes over, and a takeover ends the hold at once.
func TestRunHoldWithoutListener(t *testing.T) {
	deps := testDeps(t)
	start := func() (*Collector, *runningGroup) {
		// A process start: no state is carried over from the previous runtime.
		deps.Handoffs = NewHandoffs()
		c := newGroup(deps, "pollers")
		c.HoldDown = confopt.Duration(minHoldDown)
		r, err := startGroup(t, c)
		require.NoError(t, err)
		return c, r
	}
	c, r := start()
	assert.Equal(t, status.ControlResult{
		Role:   status.RoleActive,
		Epoch:  1,
		Result: "already active",
	}, control(t, deps, status.ActionTakeover))
	assert.Equal(t, status.ControlResult{
		Role:   status.RoleActive,
		Epoch:  1,
		Result: "not in forced standby",
	}, control(t, deps, status.ActionResume))
	assert.Equal(t, status.ControlResult{
		Role:    status.RoleForcedStandby,
		Epoch:   1,
		Result:  "forced standby",
		Changed: true,
	}, control(t, deps, status.ActionStandby))
	assert.Equal(t, groupState{
		TakeoverEpoch: 1,
		ForcedStandby: true,
	}, readGroupState(t, deps))
	assert.Equal(t, status.ControlResult{
		Role:   status.RoleForcedStandby,
		Epoch:  1,
		Result: "already in forced standby",
	}, control(t, deps, status.ActionStandby))
	r.stop(t)

	c, r = start()
	role, epoch := localRole(t, c)
	assert.Equal(t, status.RoleForcedStandby, role, "a held member stays held across a start")
	assert.Equal(t, uint64(1), epoch)

	assert.Equal(t, status.ControlResult{
		Role:    status.RolePending,
		Epoch:   1,
		Result:  "resumed: pending",
		Changed: true,
	}, control(t, deps, status.ActionResume))
	assert.Equal(t, groupState{
		TakeoverEpoch: 1,
	}, readGroupState(t, deps))
	require.Eventually(t, func() bool {
		role, _ := localRole(t, c)
		return role == status.RoleActive
	}, minHoldDown+5*time.Second, 20*time.Millisecond, "the resumed member takes over after the hold-down")
	_, epoch = localRole(t, c)
	assert.Equal(t, uint64(2), epoch)

	control(t, deps, status.ActionStandby)
	assert.Equal(t, status.ControlResult{
		Role:    status.RoleActive,
		Epoch:   3,
		Result:  "active, forced standby ended",
		Changed: true,
	}, control(t, deps, status.ActionTakeover))
	assert.Equal(t, groupState{
		TakeoverEpoch: 3,
	}, readGroupState(t, deps))
	r.stop(t)
}

// A hold whose save fails before the file is replaced changes nothing, and the runtime keeps running. One whose
// directory sync fails after the replace is in force, as the file holds it, and the reply says so.
func TestRunHoldSaveFailures(t *testing.T) {
	t.Run("before the replace", func(t *testing.T) {
		deps := testDeps(t)
		c := newGroup(deps, "pollers")
		r, err := startGroup(t, c)
		require.NoError(t, err)
		require.NoError(t, os.RemoveAll(deps.StateDir))
		require.NoError(t, os.WriteFile(deps.StateDir, nil, 0o640))

		_, err = deps.Registry.Control(context.Background(), "pollers", status.ActionStandby)
		require.Error(t, err)
		role, epoch := localRole(t, c)
		assert.Equal(t, status.RoleActive, role)
		assert.Equal(t, uint64(1), epoch)
		select {
		case err := <-r.done:
			t.Fatalf("the runtime ended: %v", err)
		default:
		}
	})
	t.Run("after the replace", func(t *testing.T) {
		deps := testDeps(t)
		c := newGroup(deps, "pollers")
		var fail atomic.Bool
		c.syncDir = func(dir string) error {
			if fail.Load() && dir == deps.StateDir {
				return errors.New("injected")
			}
			return nil
		}
		_, err := startGroup(t, c)
		require.NoError(t, err)
		fail.Store(true)

		res := control(t, deps, status.ActionStandby)
		assert.Equal(t, status.RoleForcedStandby, res.Role)
		assert.Contains(t, res.Result, "forced standby; saved, but the save is not confirmed durable: ")
		assert.Contains(t, res.Result, "injected")
		assert.Equal(t, groupState{
			TakeoverEpoch: 1,
			ForcedStandby: true,
		}, readGroupState(t, deps))
	})
}

// A takeover on a held member whose write fails ends the runtime, as every failed takeover write does, and the reply
// says the hold may have ended. The member had never taken over: its file holds the hold with epoch zero.
func TestRunHeldTakeoverWriteFailure(t *testing.T) {
	deps := testDeps(t)
	writeGroupState(t, deps, groupState{
		ForcedStandby: true,
	})
	c := newGroup(deps, "pollers")
	r, err := startGroup(t, c)
	require.NoError(t, err)
	role, epoch := localRole(t, c)
	assert.Equal(t, status.RoleForcedStandby, role)
	assert.Equal(t, uint64(0), epoch)

	require.NoError(t, os.RemoveAll(deps.StateDir))
	require.NoError(t, os.WriteFile(deps.StateDir, nil, 0o640))
	_, err = deps.Registry.Control(context.Background(), "pollers", status.ActionTakeover)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the forced standby may have ended")
	select {
	case err := <-r.done:
		assert.Error(t, err)
		close(r.done)
	case <-time.After(5 * time.Second):
		t.Fatal("the runtime did not end")
	}
	assert.Empty(t, deps.Registry.Groups())
}

// The state file decides the forced standby of a replacement runtime, whatever the previous runtime left.
func TestRunSavedHoldDecidesOverTheCarriedRole(t *testing.T) {
	tests := map[string]struct {
		carried   func(c *decision.Core)
		saved     groupState
		listener  bool
		wantRole  status.Role
		wantEpoch uint64
	}{
		"a saved hold overrides a carried active role": {
			carried: func(*decision.Core) {},
			saved: groupState{
				TakeoverEpoch: 1,
				ForcedStandby: true,
			},
			wantRole:  status.RoleForcedStandby,
			wantEpoch: 1,
		},
		// A group without a listener that is not held takes over at every start.
		"a carried hold the file no longer has ends": {
			carried: func(c *decision.Core) { c.Hold() },
			saved: groupState{
				TakeoverEpoch: 1,
			},
			wantRole:  status.RoleActive,
			wantEpoch: 2,
		},
		// A group with a listener does not promote itself, so only the saved state ends the carried hold.
		"a carried hold the file no longer has ends in a group with a listener": {
			carried: func(c *decision.Core) { c.Hold() },
			saved: groupState{
				TakeoverEpoch: 1,
			},
			listener:  true,
			wantRole:  status.RolePending,
			wantEpoch: 1,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			deps := testDeps(t)
			stopped := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			core, err := decision.New(decision.Config{
				Self:     testMemberID,
				HoldDown: defaultHoldDown,
			}, 0, stopped)
			require.NoError(t, err)
			core.Promote()
			require.Equal(t, decision.StateActive, core.Evaluate(stopped, nil).Self.State)
			tc.carried(core)
			core.Evaluate(stopped, nil)
			deps.Handoffs.Put("pollers", testMemberID, handoff{
				snapshot:  core.Snapshot(stopped),
				roleSince: stopped,
			})
			writeGroupState(t, deps, tc.saved)

			c := newGroup(deps, "pollers")
			c.now = func() time.Time { return stopped.Add(time.Millisecond) }
			if tc.listener {
				c.Listen, c.Key = peertest.FreeAddr(t), testKey
				c.newTransport = peertest.NewNetwork().Transport
			}
			_, err = startGroup(t, c)
			require.NoError(t, err)
			role, epoch := localRole(t, c)
			assert.Equal(t, tc.wantRole, role)
			assert.Equal(t, tc.wantEpoch, epoch)
		})
	}
}

// A control request waits for its reply, the runtime's stop or the caller's context. A reply sent just before the
// stop is still returned.
func TestControlWaits(t *testing.T) {
	stoppedCh := func() chan struct{} {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	tests := map[string]struct {
		ctx     context.Context
		stopped chan struct{}
		// serve, when set, receives the request and replies before the stop.
		serve   bool
		want    status.ControlResult
		wantErr error
	}{
		"a stopped runtime": {
			ctx:     context.Background(),
			stopped: stoppedCh(),
			wantErr: status.ErrStopped,
		},
		"a context that ends first": {
			ctx:     canceled,
			stopped: make(chan struct{}),
			wantErr: context.Canceled,
		},
		"a reply sent before the stop": {
			ctx:     context.Background(),
			stopped: make(chan struct{}),
			serve:   true,
			want: status.ControlResult{
				Role:   status.RoleActive,
				Epoch:  4,
				Result: "active",
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := &groupRuntime{
				controlCh: make(chan controlRequest),
				stopped:   tc.stopped,
			}
			if tc.serve {
				go func() {
					req := <-r.controlCh
					req.reply <- controlReply{
						result: status.ControlResult{
							Role:   status.RoleActive,
							Epoch:  4,
							Result: "active",
						},
					}
					close(r.stopped)
				}()
			}
			got, err := r.control(tc.ctx, status.ActionTakeover)
			assert.ErrorIs(t, err, tc.wantErr)
			assert.Equal(t, tc.want, got)
		})
	}
}
