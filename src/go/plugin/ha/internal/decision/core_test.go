// SPDX-License-Identifier: GPL-3.0-or-later

package decision

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNew(t *testing.T) {
	tests := map[string]struct {
		cfg     Config
		wantErr bool
	}{
		"valid": {cfg: Config{
			Self:     "a",
			HoldDown: time.Second,
		}},
		"empty identity": {cfg: Config{
			HoldDown: time.Second,
		}, wantErr: true},
		"zero hold-down": {cfg: Config{
			Self: "a",
		}, wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			core, err := New(tc.cfg, 0, testStart)
			if tc.wantErr {
				assert.Error(t, err)
				assert.Nil(t, core)
				return
			}
			assert.NoError(t, err)
			assert.NotNil(t, core)
		})
	}
}

func newTestCore(t *testing.T, self string, epoch uint64) *Core {
	t.Helper()
	core, err := New(Config{
		Self:     self,
		HoldDown: testHoldDown,
	}, epoch, testStart)
	require.NoError(t, err)
	return core
}

func TestEvaluate(t *testing.T) {
	at := func(d time.Duration) time.Time { return testStart.Add(d) }

	tests := map[string]struct {
		epoch uint64
		units []string
		prep  func(c *Core)
		now   time.Time
		peers []Member
		want  Decision
	}{
		"pending at start owns nothing": {
			units: []string{"u"},
			now:   at(time.Second),
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StatePending,
					Units: []HeldUnit{{ID: "u"}},
				},
				Units:          []Unit{{ID: "u", Candidates: []string{"a"}}},
				NextEvaluation: at(testHoldDown),
			},
		},
		"pending without units wakes at the end of the hold-down": {
			now: at(time.Second),
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StatePending,
				},
				Units:          []Unit{},
				NextEvaluation: at(5 * time.Second),
			},
		},
		"of two entries with one ID and epoch the more advanced state is used": {
			now: at(time.Second),
			peers: []Member{
				{ID: "b", State: StateStandby, Epoch: 2},
				{ID: "b", State: StateActive, Epoch: 2},
			},
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateStandby,
				},
				Active:        "b",
				ActiveMembers: []string{"b"},
				Units:         []Unit{},
			},
		},
		"invalid and duplicate peers are ignored": {
			now: at(time.Second),
			peers: []Member{
				{ID: "", State: StateActive, Epoch: 9},
				{ID: "a", State: StateActive, Epoch: 9},
				{ID: "b", State: StateStandby, Epoch: 1, Units: []HeldUnit{{ID: "x"}, {ID: "x"}, {ID: ""}}},
				{ID: "b", State: StateActive, Epoch: 3, Units: []HeldUnit{{ID: "y"}}},
			},
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateStandby,
				},
				Active:        "b",
				ActiveMembers: []string{"b"},
				Units:         []Unit{{ID: "y", Owner: "b", Candidates: []string{"b"}}},
			},
		},
		"a unit the active member lacks goes to its first-ranked collector, not its first-ranked holder": {
			now: at(time.Second),
			peers: []Member{
				{ID: "b", State: StateActive, Epoch: 1, Units: []HeldUnit{{ID: "s", Collecting: true}}},
				{ID: "c", State: StateStandby, Units: []HeldUnit{{ID: "x"}}},
				{ID: "d", State: StateStandby, Units: []HeldUnit{{ID: "x", Collecting: true}}},
				{ID: "e", State: StateStandby, Units: []HeldUnit{{ID: "x", Collecting: true}}},
			},
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateStandby,
				},
				Active:        "b",
				ActiveMembers: []string{"b"},
				Units: []Unit{
					{ID: "s", Owner: "b", Candidates: []string{"b"}},
					{ID: "x", Owner: "d", Candidates: []string{"c", "d", "e"}},
				},
			},
		},
		"the active member owns a unit it has, whoever collects it": {
			now: at(time.Second),
			peers: []Member{
				{ID: "b", State: StateActive, Epoch: 1, Units: []HeldUnit{{ID: "x"}}},
				{ID: "c", State: StateStandby, Units: []HeldUnit{{ID: "x", Collecting: true}}},
			},
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateStandby,
				},
				Active:        "b",
				ActiveMembers: []string{"b"},
				Units:         []Unit{{ID: "x", Owner: "b", Candidates: []string{"b", "c"}}},
			},
		},
		"with no collector the first-ranked holder owns the unit and advertises it": {
			units: []string{"x"},
			now:   at(time.Second),
			peers: []Member{
				{ID: "b", State: StateActive, Epoch: 1},
				{ID: "c", State: StateStandby, Units: []HeldUnit{{ID: "x"}}},
			},
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateStandby,
					Units: []HeldUnit{{ID: "x", Collecting: true}},
				},
				Active:        "b",
				ActiveMembers: []string{"b"},
				Units:         []Unit{{ID: "x", Owner: "a", Candidates: []string{"a", "c"}}},
			},
		},
		"with no active member visible a member keeps what it collects and claims nothing new": {
			units: []string{"u"},
			prep: func(c *Core) {
				c.Evaluate(at(time.Second), []Member{{ID: "b", State: StateActive, Epoch: 1}})
				c.SetUnits([]string{"u", "w"})
			},
			now:   at(2 * time.Second),
			peers: []Member{{ID: "c", Units: []HeldUnit{{ID: "v", Collecting: true}}}},
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StatePending,
					Units: []HeldUnit{{ID: "u", Collecting: true}, {ID: "w"}},
				},
				Units: []Unit{
					{ID: "u", Owner: "a", Candidates: []string{"a"}},
					{ID: "v", Owner: "c", Candidates: []string{"c"}},
					{ID: "w", Candidates: []string{"a"}},
				},
				NextEvaluation: at(2*time.Second + testHoldDown),
			},
		},
		"takeover epoch is above every epoch seen": {
			epoch: 2,
			prep: func(c *Core) {
				c.Evaluate(at(time.Second), []Member{{ID: "b", State: StateActive, Epoch: 7}})
				c.Evaluate(at(2*time.Second), nil)
			},
			now: at(7 * time.Second),
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateActive,
					Epoch: 8,
				},
				PersistEpoch:  true,
				Active:        "a",
				ActiveMembers: []string{"a"},
				Units:         []Unit{},
			},
		},
		"a pending member does not defer to a higher-ranked standby peer": {
			now:   at(6 * time.Second),
			peers: []Member{{ID: "b", State: StateStandby, Epoch: 1}},
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateActive,
					Epoch: 2,
				},
				PersistEpoch:  true,
				Active:        "a",
				ActiveMembers: []string{"a"},
				Units:         []Unit{},
			},
		},
		"a pending member defers to a higher-ranked pending peer up to twice the hold-down": {
			now:   at(6 * time.Second),
			peers: []Member{{ID: "b", State: StatePending, Epoch: 1}},
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StatePending,
				},
				Units:          []Unit{},
				NextEvaluation: at(10 * time.Second),
			},
		},
		"an active member keeps its role against a lower-ranked active peer": {
			epoch: 4,
			prep:  func(c *Core) { c.Promote(); c.Evaluate(at(time.Second), nil) },
			now:   at(2 * time.Second),
			peers: []Member{{ID: "b", State: StateActive, Epoch: 5}},
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateActive,
					Epoch: 5,
				},
				Active:        "a",
				ActiveMembers: []string{"a", "b"},
				Units:         []Unit{},
			},
		},
		"a takeover request on an active member changes nothing": {
			epoch: 4,
			prep: func(c *Core) {
				c.Promote()
				c.Evaluate(at(time.Second), nil)
				c.Promote()
			},
			now: at(2 * time.Second),
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateActive,
					Epoch: 5,
				},
				Active:        "a",
				ActiveMembers: []string{"a"},
				Units:         []Unit{},
			},
		},
		"an active member steps down for a higher-ranked active peer": {
			prep:  func(c *Core) { c.Promote(); c.Evaluate(at(time.Second), nil) },
			now:   at(2 * time.Second),
			peers: []Member{{ID: "b", State: StateActive, Epoch: 2}},
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateStandby,
					Epoch: 1,
				},
				Active:        "b",
				ActiveMembers: []string{"b"},
				Units:         []Unit{},
			},
		},
		"a resumed active member trusts its view until it shows the new active member": {
			prep: func(c *Core) {
				c.Promote()
				c.Evaluate(at(time.Second), []Member{{ID: "b", State: StateStandby}})
			},
			// A stale view after a long pause still shows b as standby.
			now:   at(time.Minute),
			peers: []Member{{ID: "b", State: StateStandby}},
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateActive,
					Epoch: 1,
				},
				Active:        "a",
				ActiveMembers: []string{"a"},
				Units:         []Unit{},
			},
		},
		"a new unit set replaces the previous one": {
			units: []string{"u"},
			prep: func(c *Core) {
				c.SetUnits([]string{"v", "", "v"})
			},
			now: at(4 * time.Second),
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StatePending,
					Units: []HeldUnit{{ID: "v"}},
				},
				Units:          []Unit{{ID: "v", Candidates: []string{"a"}}},
				NextEvaluation: at(5 * time.Second),
			},
		},
		"a held member keeps its epoch and advertises no units": {
			epoch: 3,
			units: []string{"u"},
			prep:  func(c *Core) { c.Hold() },
			now:   at(time.Second),
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateForcedStandby,
					Epoch: 3,
				},
				Units: []Unit{{ID: "u", Candidates: []string{}}},
			},
		},
		"a held active member steps down without a new epoch": {
			units: []string{"u"},
			prep: func(c *Core) {
				c.Evaluate(at(testHoldDown), nil)
				c.Hold()
			},
			now: at(testHoldDown + time.Second),
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateForcedStandby,
					Epoch: 1,
				},
				Units: []Unit{{ID: "u", Candidates: []string{}}},
			},
		},
		"a unit only a held member has stays without an owner while an active peer is visible": {
			units: []string{"u"},
			prep:  func(c *Core) { c.Hold() },
			now:   at(time.Second),
			peers: []Member{{ID: "b", State: StateActive, Epoch: 2}},
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateForcedStandby,
				},
				Active:        "b",
				ActiveMembers: []string{"b"},
				Units:         []Unit{{ID: "u", Candidates: []string{}}},
			},
		},
		"a held member never owns a unit an active peer has": {
			units: []string{"u"},
			prep:  func(c *Core) { c.Hold() },
			now:   at(time.Second),
			peers: []Member{{ID: "b", State: StateActive, Epoch: 2, Units: []HeldUnit{{ID: "u", Collecting: true}}}},
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateForcedStandby,
				},
				Active:        "b",
				ActiveMembers: []string{"b"},
				Units:         []Unit{{ID: "u", Owner: "b", Candidates: []string{"b"}}},
			},
		},
		"a held peer is never a candidate, even with a stale claim": {
			units: []string{"s"},
			now:   at(time.Second),
			peers: []Member{
				{ID: "b", State: StateForcedStandby, Epoch: 5, Units: []HeldUnit{{ID: "s", Collecting: true}}},
				{ID: "c", State: StateActive, Epoch: 2},
			},
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateStandby,
					Units: []HeldUnit{{ID: "s", Collecting: true}},
				},
				Active:        "c",
				ActiveMembers: []string{"c"},
				Units:         []Unit{{ID: "s", Owner: "a", Candidates: []string{"a"}}},
			},
		},
		"a held peer's stale list adds no unit": {
			units: []string{"s"},
			now:   at(time.Second),
			peers: []Member{
				{ID: "b", State: StateForcedStandby, Epoch: 5, Units: []HeldUnit{
					{ID: "only-b", Collecting: true},
					{ID: "s", Collecting: true},
				}},
				{ID: "c", State: StateActive, Epoch: 2},
			},
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateStandby,
					Units: []HeldUnit{{ID: "s", Collecting: true}},
				},
				Active:        "c",
				ActiveMembers: []string{"c"},
				Units:         []Unit{{ID: "s", Owner: "a", Candidates: []string{"a"}}},
			},
		},
		"a released member that sees an active member is standby": {
			units: []string{"u"},
			prep: func(c *Core) {
				c.Hold()
				c.Evaluate(at(time.Second), nil)
				c.Release()
			},
			now:   at(2 * time.Second),
			peers: []Member{{ID: "b", State: StateActive, Epoch: 1}},
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateStandby,
					Units: []HeldUnit{{ID: "u", Collecting: true}},
				},
				Active:        "b",
				ActiveMembers: []string{"b"},
				Units:         []Unit{{ID: "u", Owner: "a", Candidates: []string{"a"}}},
			},
		},
		"a released member with no active member waits a full hold-down": {
			units: []string{"u"},
			prep: func(c *Core) {
				c.Hold()
				c.Evaluate(at(10*time.Second), nil)
				c.Release()
			},
			now: at(11 * time.Second),
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StatePending,
					Units: []HeldUnit{{ID: "u"}},
				},
				Units:          []Unit{{ID: "u", Candidates: []string{"a"}}},
				NextEvaluation: at(11*time.Second + testHoldDown),
			},
		},
		"a promotion ends a forced standby with an epoch above every epoch seen while held": {
			units: []string{"u"},
			prep: func(c *Core) {
				c.Hold()
				c.Evaluate(at(time.Second), []Member{{ID: "b", State: StateActive, Epoch: 7}})
				c.Promote()
			},
			now: at(2 * time.Second),
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateActive,
					Epoch: 8,
					Units: []HeldUnit{{ID: "u", Collecting: true}},
				},
				PersistEpoch:  true,
				Active:        "a",
				ActiveMembers: []string{"a"},
				Units:         []Unit{{ID: "u", Owner: "a", Candidates: []string{"a"}}},
			},
		},
		"a hold cancels a promotion not yet applied": {
			units: []string{"u"},
			prep: func(c *Core) {
				c.Promote()
				c.Hold()
			},
			now: at(time.Second),
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateForcedStandby,
				},
				Units: []Unit{{ID: "u", Candidates: []string{}}},
			},
		},
		"a promotion cancels a hold not yet applied": {
			units: []string{"u"},
			prep: func(c *Core) {
				c.Hold()
				c.Promote()
			},
			now: at(time.Second),
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateActive,
					Epoch: 1,
					Units: []HeldUnit{{ID: "u", Collecting: true}},
				},
				PersistEpoch:  true,
				Active:        "a",
				ActiveMembers: []string{"a"},
				Units:         []Unit{{ID: "u", Owner: "a", Candidates: []string{"a"}}},
			},
		},
		"of two entries with one ID and rank, a standby entry is used over a held one": {
			now: at(time.Second),
			peers: []Member{
				{ID: "b", State: StateForcedStandby, Epoch: 1, Units: []HeldUnit{{ID: "v"}}},
				{ID: "b", State: StateStandby, Epoch: 1, Units: []HeldUnit{{ID: "v"}}},
				{ID: "c", State: StateActive, Epoch: 2},
			},
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateStandby,
				},
				Active:        "c",
				ActiveMembers: []string{"c"},
				Units:         []Unit{{ID: "v", Owner: "b", Candidates: []string{"b"}}},
			},
		},
		"of two entries with one ID and rank, a held entry is used over a pending one": {
			now: at(time.Second),
			peers: []Member{
				{ID: "b", State: StatePending, Epoch: 1, Units: []HeldUnit{{ID: "v"}}},
				{ID: "b", State: StateForcedStandby, Epoch: 1, Units: []HeldUnit{{ID: "v"}}},
				{ID: "c", State: StateActive, Epoch: 2},
			},
			want: Decision{
				Self: Member{
					ID:    "a",
					State: StateStandby,
				},
				Active:        "c",
				ActiveMembers: []string{"c"},
				// The pending entry would make b the owner of v; the held one's list is stale and adds nothing.
				Units: []Unit{},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			core := newTestCore(t, "a", tc.epoch)
			core.SetUnits(tc.units)
			if tc.prep != nil {
				tc.prep(core)
			}
			assert.Equal(t, tc.want, core.Evaluate(tc.now, tc.peers))
		})
	}
}

func TestDecisionLookups(t *testing.T) {
	d := Decision{
		Self: Member{
			ID: "a",
		},
		Units: []Unit{
			{ID: "p", Owner: "a", Candidates: []string{"a", "b"}},
			{ID: "q", Owner: "b", Candidates: []string{"b"}},
			{ID: "r", Candidates: []string{"a"}},
		},
		ActiveMembers: []string{"a", "b"},
	}
	tests := map[string]struct {
		unit      string
		wantOwns  bool
		wantFound bool
	}{
		"owned":         {unit: "p", wantOwns: true, wantFound: true},
		"owned by peer": {unit: "q", wantFound: true},
		"no owner":      {unit: "r", wantFound: true},
		"unknown":       {unit: "z"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, found := d.Unit(tc.unit)
			assert.Equal(t, tc.wantFound, found)
			assert.Equal(t, tc.wantOwns, d.Owns(tc.unit))
		})
	}
	assert.True(t, d.Split())
}
