// SPDX-License-Identifier: GPL-3.0-or-later

package status

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func member(id string, epoch uint64) MemberState {
	return MemberState{
		Member: Member{
			ID:   id,
			Name: "host-" + id,
		},
		Role:  RoleActive,
		Epoch: epoch,
		Since: time.Unix(int64(epoch), 0),
	}
}

func TestRegistry(t *testing.T) {
	r := NewRegistry()
	b := r.Publish("b", []MemberState{member("1", 1)}, nil)
	a := r.Publish("a", []MemberState{member("1", 4)}, nil)
	assert.Equal(t, []Group{
		{Name: "a", Members: []MemberState{member("1", 4)}},
		{Name: "b", Members: []MemberState{member("1", 1)}},
	}, r.Groups(), "groups are sorted by name")

	// A successor's entry survives its predecessor's late Close.
	successor := r.Publish("b", []MemberState{member("1", 2)}, nil)
	b.Close()
	assert.Equal(t, []Group{
		{Name: "a", Members: []MemberState{member("1", 4)}},
		{Name: "b", Members: []MemberState{member("1", 2)}},
	}, r.Groups())

	successor.Close()
	successor.Close()
	a.Close()
	assert.Empty(t, r.Groups())
}

// Callers cannot change published rows through the slices they passed or received.
func TestRegistryCopiesRows(t *testing.T) {
	r := NewRegistry()
	rows := []MemberState{member("1", 1)}
	r.Publish("a", rows, nil)
	rows[0].Epoch = 9
	got := r.Groups()
	got[0].Members[0].Epoch = 8
	assert.Equal(t, []Group{{Name: "a", Members: []MemberState{member("1", 1)}}}, r.Groups())
}

// Updates and control requests reach only the current publication of a group.
func TestRegistryUpdateAndControl(t *testing.T) {
	r := NewRegistry()
	var called []string
	hook := func(name string) Control {
		return func(context.Context, Action) (ControlResult, error) {
			called = append(called, name)
			return ControlResult{Role: RoleForcedStandby, Epoch: 2, Result: "forced standby"}, nil
		}
	}
	old := r.Publish("a", []MemberState{member("1", 1)}, hook("old"))
	current := r.Publish("a", []MemberState{member("1", 2)}, hook("current"))
	r.Publish("b", nil, nil)

	units := []UnitState{{ID: "manual:x", Owner: Member{ID: "1"}, Candidates: []Member{{ID: "1"}}}}
	old.Update([]MemberState{member("1", 7)}, nil)
	current.Update([]MemberState{member("1", 3)}, units)
	assert.Equal(t, []Group{
		{Name: "a", Members: []MemberState{member("1", 3)}, Units: units},
		{Name: "b", Members: nil},
	}, r.Groups())

	ctx := context.Background()
	res, err := r.Control(ctx, "a", ActionStandby)
	assert.NoError(t, err)
	assert.Equal(t, ControlResult{Role: RoleForcedStandby, Epoch: 2, Result: "forced standby"}, res)
	_, err = r.Control(ctx, "b", ActionStandby)
	assert.ErrorIs(t, err, ErrNotRunning, "a group without a control hook")
	_, err = r.Control(ctx, "c", ActionStandby)
	assert.ErrorIs(t, err, ErrNotRunning, "a group that does not run")
	current.Close()
	_, err = r.Control(ctx, "a", ActionStandby)
	assert.ErrorIs(t, err, ErrNotRunning, "a withdrawn group")
	assert.Equal(t, []string{"current"}, called)
}

// The hook runs without the registry's lock: it may update the group's rows while it applies the request.
func TestRegistryControlWithoutLock(t *testing.T) {
	r := NewRegistry()
	var pub *Publication
	pub = r.Publish("a", nil, func(context.Context, Action) (ControlResult, error) {
		pub.Update([]MemberState{member("1", 5)}, nil)
		return ControlResult{}, nil
	})
	_, err := r.Control(context.Background(), "a", ActionResume)
	require.NoError(t, err)
	assert.Equal(t, []Group{{Name: "a", Members: []MemberState{member("1", 5)}}}, r.Groups())
}
