// SPDX-License-Identifier: GPL-3.0-or-later

package status

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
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

// Updates and promotions reach only the current publication of a group.
func TestRegistryUpdateAndPromote(t *testing.T) {
	r := NewRegistry()
	var promoted []string
	old := r.Publish("a", []MemberState{member("1", 1)}, func() { promoted = append(promoted, "old") })
	current := r.Publish("a", []MemberState{member("1", 2)}, func() { promoted = append(promoted, "current") })
	r.Publish("b", nil, nil)

	units := []UnitState{{ID: "manual:x", Owner: Member{ID: "1"}, Candidates: []Member{{ID: "1"}}}}
	old.Update([]MemberState{member("1", 7)}, nil)
	current.Update([]MemberState{member("1", 3)}, units)
	assert.Equal(t, []Group{
		{Name: "a", Members: []MemberState{member("1", 3)}, Units: units},
		{Name: "b", Members: nil},
	}, r.Groups())

	assert.True(t, r.Promote("a"))
	assert.False(t, r.Promote("b"), "a group without a promotion")
	assert.False(t, r.Promote("c"), "a group that does not run")
	current.Close()
	assert.False(t, r.Promote("a"), "a withdrawn group")
	assert.Equal(t, []string{"current"}, promoted)
}
