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
			LeaseTTL: time.Second,
		}},
		"empty identity": {cfg: Config{
			HoldDown: time.Second,
			LeaseTTL: time.Second,
		}, wantErr: true},
		"zero hold-down": {cfg: Config{
			Self:     "a",
			LeaseTTL: time.Second,
		}, wantErr: true},
		"negative lease": {cfg: Config{
			Self:     "a",
			HoldDown: time.Second,
			LeaseTTL: -time.Second,
		}, wantErr: true},
		"zero lease length": {cfg: Config{
			Self:     "a",
			HoldDown: time.Second,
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
		LeaseTTL: testLeaseTTL,
	}, epoch, testStart)
	require.NoError(t, err)
	return core
}

func TestEvaluate(t *testing.T) {
	at := func(d time.Duration) time.Time { return testStart.Add(d) }

	tests := map[string]struct {
		epoch  uint64
		leases []string
		prep   func(c *Core)
		now    time.Time
		peers  []Member
		want   Decision
	}{
		"pending at start owns nothing and wakes at the first deadline": {
			leases: []string{"u"},
			now:    at(time.Second),
			want: Decision{
				State: StatePending,
				Self: Member{
					ID:    "a",
					Role:  RoleStandby,
					Units: []string{"u"},
				},
				Units:          []Unit{{ID: "u", Candidates: []string{"a"}}},
				NextEvaluation: at(3 * time.Second),
			},
		},
		"invalid and duplicate peers are ignored": {
			now: at(time.Second),
			peers: []Member{
				{ID: "", Role: RoleActive, Epoch: 9},
				{ID: "a", Role: RoleActive, Epoch: 9},
				{ID: "b", Role: RoleStandby, Epoch: 1, Units: []string{"x", "x", ""}},
				{ID: "b", Role: RoleActive, Epoch: 3, Units: []string{"y"}},
			},
			want: Decision{
				State: StateStandby,
				Self: Member{
					ID:   "a",
					Role: RoleStandby,
				},
				Active:        "b",
				ActiveMembers: []string{"b"},
				Units:         []Unit{{ID: "y", Owner: "b", Candidates: []string{"b"}}},
			},
		},
		"takeover epoch is above every epoch seen": {
			epoch: 2,
			prep: func(c *Core) {
				c.Evaluate(at(time.Second), []Member{{ID: "b", Role: RoleActive, Epoch: 7}})
				c.Evaluate(at(2*time.Second), nil)
			},
			now: at(7 * time.Second),
			want: Decision{
				State: StateActive,
				Self: Member{
					ID:    "a",
					Role:  RoleActive,
					Epoch: 8,
				},
				PersistEpoch:  true,
				Active:        "a",
				ActiveMembers: []string{"a"},
				Units:         []Unit{},
			},
		},
		"a pending member that does not rank first waits for twice the hold-down": {
			now:   at(6 * time.Second),
			peers: []Member{{ID: "b", Role: RoleStandby, Epoch: 1}},
			want: Decision{
				State: StatePending,
				Self: Member{
					ID:   "a",
					Role: RoleStandby,
				},
				Units:          []Unit{},
				NextEvaluation: at(10 * time.Second),
			},
		},
		"an active member keeps its role against a lower-ranked active peer": {
			epoch: 4,
			prep:  func(c *Core) { c.Promote(); c.Evaluate(at(time.Second), nil) },
			now:   at(2 * time.Second),
			peers: []Member{{ID: "b", Role: RoleActive, Epoch: 5}},
			want: Decision{
				State: StateActive,
				Self: Member{
					ID:    "a",
					Role:  RoleActive,
					Epoch: 5,
				},
				Active:        "a",
				ActiveMembers: []string{"a", "b"},
				Units:         []Unit{},
			},
		},
		"an active member steps down for a higher-ranked active peer": {
			prep:  func(c *Core) { c.Promote(); c.Evaluate(at(time.Second), nil) },
			now:   at(2 * time.Second),
			peers: []Member{{ID: "b", Role: RoleActive, Epoch: 2}},
			want: Decision{
				State: StateStandby,
				Self: Member{
					ID:    "a",
					Role:  RoleStandby,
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
				c.Evaluate(at(time.Second), []Member{{ID: "b", Role: RoleStandby}})
			},
			// A stale view after a long pause still shows b as standby.
			now:   at(time.Minute),
			peers: []Member{{ID: "b", Role: RoleStandby}},
			want: Decision{
				State: StateActive,
				Self: Member{
					ID:    "a",
					Role:  RoleActive,
					Epoch: 1,
				},
				Active:        "a",
				ActiveMembers: []string{"a"},
				Units:         []Unit{},
			},
		},
		"expired leases leave the unit list and renewed ones set the wake time": {
			leases: []string{"u"},
			prep: func(c *Core) {
				c.Lease("v", at(2*time.Second))
				c.Lease("v", at(time.Second)) // an older renewal does not shorten the lease
			},
			now: at(4 * time.Second),
			want: Decision{
				State: StatePending,
				Self: Member{
					ID:    "a",
					Role:  RoleStandby,
					Units: []string{"v"},
				},
				Units:          []Unit{{ID: "v", Candidates: []string{"a"}}},
				NextEvaluation: at(5 * time.Second),
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			core := newTestCore(t, "a", tc.epoch)
			for _, u := range tc.leases {
				core.Lease(u, testStart)
			}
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
