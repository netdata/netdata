// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"net"
	"testing"
	"time"

	"github.com/hashicorp/memberlist"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
)

// A member keeps the newest unit list of each peer, whichever way the lists arrive: by a message when the list
// changes, by the join or push/pull state exchange, or before it knows the sender. The paths run concurrently, so an
// older list can arrive last.
func TestUnitListKeepsTheNewest(t *testing.T) {
	sender := newUnitsMember(t, "b")
	older := advertiseUnits(t, sender, nil)
	newer := advertiseUnits(t, sender, []decision.AdvertisedUnit{{ID: "u1", Collecting: true}})

	tests := map[string]struct {
		deliver func(d *delegate)
	}{
		"message, then an older state exchange": {
			deliver: func(d *delegate) {
				knowMember(t, d.m, "b")
				d.NotifyMsg(newer)
				d.MergeRemoteState(older, false)
			},
		},
		"state exchange, then an older message": {
			deliver: func(d *delegate) {
				knowMember(t, d.m, "b")
				d.MergeRemoteState(newer, false)
				d.NotifyMsg(older)
			},
		},
		"message, then an older message": {
			deliver: func(d *delegate) {
				knowMember(t, d.m, "b")
				d.NotifyMsg(newer)
				d.NotifyMsg(older)
			},
		},
		"message before the sender is known, then the join's older state": {
			deliver: func(d *delegate) {
				d.NotifyMsg(newer)
				knowMember(t, d.m, "b")
				d.MergeRemoteState(older, true)
			},
		},
		"older, then newer": {
			deliver: func(d *delegate) {
				knowMember(t, d.m, "b")
				d.MergeRemoteState(older, true)
				d.NotifyMsg(newer)
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			receiver := newUnitsMember(t, "a")
			tc.deliver(&delegate{m: receiver})

			p, ok := peerByID(receiver.View(), "b")
			require.True(t, ok)
			assert.Equal(t, []decision.AdvertisedUnit{{ID: "u1", Collecting: true}}, p.Advertised.Units)
		})
	}
}

// A restarted member counts its lists from the start again, and its first list still replaces the last list of its
// previous runtime; within the new runtime, an older list is ignored again.
func TestUnitListOfARestartedMember(t *testing.T) {
	receiver := newUnitsMember(t, "a")
	d := &delegate{m: receiver}
	knowMember(t, receiver, "b")

	previous := newUnitsMember(t, "b")
	advertiseUnits(t, previous, []decision.AdvertisedUnit{{ID: "u1"}})
	d.NotifyMsg(advertiseUnits(t, previous, []decision.AdvertisedUnit{{ID: "u1"}, {ID: "u2"}}))

	restarted := newUnitsMember(t, "b")
	first := restarted.units
	d.NotifyMsg(advertiseUnits(t, restarted, []decision.AdvertisedUnit{{ID: "u3"}}))
	p, _ := peerByID(receiver.View(), "b")
	assert.Equal(t, []decision.AdvertisedUnit{{ID: "u3"}}, p.Advertised.Units, "the restarted member's list")

	d.MergeRemoteState(first, false)
	p, _ = peerByID(receiver.View(), "b")
	assert.Equal(t, []decision.AdvertisedUnit{{ID: "u3"}}, p.Advertised.Units, "an older list of the new runtime")
}

// The list of a member that never becomes known is forgotten as a departed member's list is, so a member that joins
// later starts with the lists it sends then.
func TestUnitListOfAnUnknownMemberIsForgotten(t *testing.T) {
	const forgetAfter = time.Minute
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	receiver := newUnitsMember(t, "a")
	receiver.cfg.forgetAfter = forgetAfter
	receiver.now = func() time.Time { return now }
	d := &delegate{m: receiver}

	d.NotifyMsg(advertiseUnits(t, newUnitsMember(t, "x"), []decision.AdvertisedUnit{{ID: "u1"}}))
	now = now.Add(forgetAfter)
	receiver.forgetDeparted()
	knowMember(t, receiver, "x")

	p, ok := peerByID(receiver.View(), "x")
	require.True(t, ok)
	assert.Empty(t, p.Advertised.Units)
}

// newUnitsMember returns a member that is not started, so lists are delivered to it by hand.
func newUnitsMember(t *testing.T, id string) *Membership {
	t.Helper()
	m, err := New(Config{
		Group:          "g",
		ID:             id,
		Name:           "host-" + id,
		Listen:         "127.0.0.1:7946",
		Key:            testKey,
		FailureTimeout: time.Second,
	})
	require.NoError(t, err)
	return m
}

// advertiseUnits makes m advertise units and returns the unit list it sends for them.
func advertiseUnits(t *testing.T, m *Membership, units []decision.AdvertisedUnit) []byte {
	t.Helper()
	require.NoError(t, m.Advertise(decision.Member{
		ID:    m.cfg.ID,
		Role:  decision.RoleStandby,
		Units: units,
	}, nil))
	return clone(m.units)
}

// knowMember makes id an alive member of m, as memberlist reports a member that joins.
func knowMember(t *testing.T, m *Membership, id string) {
	t.Helper()
	b, err := encodeMeta(meta{
		Role: decision.RoleStandby,
		Name: "host-" + id,
	})
	require.NoError(t, err)
	m.nodeAlive(&memberlist.Node{
		Name: id,
		Addr: net.ParseIP("127.0.0.2"),
		Port: 7946,
		Meta: b,
	})
}
