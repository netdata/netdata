// SPDX-License-Identifier: GPL-3.0-or-later

package status

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func member(id string, epoch uint64) MemberRow {
	return MemberRow{
		Identity: Identity{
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
	b := r.Publish(Group{Name: "b", Members: []MemberRow{member("1", 1)}}, nil)
	a := r.Publish(Group{Name: "a", Members: []MemberRow{member("1", 4)}}, nil)
	assert.Equal(t, []Group{
		{Name: "a", Members: []MemberRow{member("1", 4)}},
		{Name: "b", Members: []MemberRow{member("1", 1)}},
	}, r.Groups(), "groups are sorted by name")

	// A successor's entry survives its predecessor's late Close.
	successor := r.Publish(Group{Name: "b", Members: []MemberRow{member("1", 2)}}, nil)
	b.Close()
	assert.Equal(t, []Group{
		{Name: "a", Members: []MemberRow{member("1", 4)}},
		{Name: "b", Members: []MemberRow{member("1", 2)}},
	}, r.Groups())

	successor.Close()
	successor.Close()
	a.Close()
	assert.Empty(t, r.Groups())
}

// Callers cannot change published rows through the slices they passed or received.
func TestRegistryCopiesRows(t *testing.T) {
	r := NewRegistry()
	rows := []MemberRow{member("1", 1)}
	units := []UnitRow{{ID: "manual:x"}}
	r.Publish(Group{Name: "a", Members: rows, Units: units}, nil)
	rows[0].Epoch = 9
	units[0].ID = "changed"
	got := r.Groups()
	got[0].Members[0].Epoch = 8
	require.Len(t, got[0].Units, 1)
	got[0].Units[0].ID = "changed again"
	assert.Equal(t, []Group{{
		Name:    "a",
		Members: []MemberRow{member("1", 1)},
		Units:   []UnitRow{{ID: "manual:x"}},
	}}, r.Groups())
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
	old := r.Publish(Group{Name: "a", Members: []MemberRow{member("1", 1)}}, hook("old"))
	current := r.Publish(Group{Name: "a", Members: []MemberRow{member("1", 2)}}, hook("current"))
	r.Publish(Group{Name: "b"}, nil)

	units := []UnitRow{{ID: "manual:x", Owner: Identity{ID: "1"}, Candidates: []Identity{{ID: "1"}}}}
	old.Update([]MemberRow{member("1", 7)}, nil)
	current.Update([]MemberRow{member("1", 3)}, units)
	assert.Equal(t, []Group{
		{Name: "a", Members: []MemberRow{member("1", 3)}, Units: units},
		{Name: "b", Members: nil},
	}, r.Groups())

	ctx := context.Background()
	res, err := r.Control(ctx, "a", ActionHold)
	assert.NoError(t, err)
	assert.Equal(t, ControlResult{Role: RoleForcedStandby, Epoch: 2, Result: "forced standby"}, res)
	_, err = r.Control(ctx, "b", ActionHold)
	assert.ErrorIs(t, err, ErrNotRunning, "a group without a control hook")
	_, err = r.Control(ctx, "c", ActionHold)
	assert.ErrorIs(t, err, ErrNotRunning, "a group that does not run")
	current.Close()
	_, err = r.Control(ctx, "a", ActionHold)
	assert.ErrorIs(t, err, ErrNotRunning, "a withdrawn group")
	assert.Equal(t, []string{"current"}, called)
}

// The hook runs without the registry's lock: it may update the group's rows while it applies the request.
func TestRegistryControlWithoutLock(t *testing.T) {
	r := NewRegistry()
	var pub *Publication
	pub = r.Publish(Group{Name: "a"}, func(context.Context, Action) (ControlResult, error) {
		pub.Update([]MemberRow{member("1", 5)}, nil)
		return ControlResult{}, nil
	})
	_, err := r.Control(context.Background(), "a", ActionResume)
	require.NoError(t, err)
	assert.Equal(t, []Group{{Name: "a", Members: []MemberRow{member("1", 5)}}}, r.Groups())
}
