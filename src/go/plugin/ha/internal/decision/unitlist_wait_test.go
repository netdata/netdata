// SPDX-License-Identifier: GPL-3.0-or-later

package decision

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testUnitListWait = 3 * time.Second

func TestEvaluateWaitsForMissingUnitLists(t *testing.T) {
	at := func(d time.Duration) time.Time { return testStart.Add(d) }
	active := func(units ...AdvertisedUnit) Member {
		return Member{
			ID:    "a",
			Role:  RoleActive,
			Epoch: 1,
			Units: units,
		}
	}
	activeWithoutList := Member{
		ID:           "a",
		Role:         RoleActive,
		Epoch:        1,
		UnitsMissing: true,
	}
	joining := Member{
		ID:           "c",
		Role:         RolePending,
		UnitsMissing: true,
	}
	collecting := AdvertisedUnit{
		ID:         "u",
		Collecting: true,
	}

	type step struct {
		now   time.Time
		peers []Member
	}
	tests := map[string]struct {
		self      string
		promote   bool
		steps     []step
		wantOwner string
		wantNext  time.Time
	}{
		"a joining member does not take the unit of an active member whose list is missing": {
			self:     "b",
			steps:    []step{{now: at(time.Second), peers: []Member{activeWithoutList}}},
			wantNext: at(time.Second + testUnitListWait),
		},
		"the list that arrives decides": {
			self: "b",
			steps: []step{
				{now: at(time.Second), peers: []Member{activeWithoutList}},
				{now: at(2 * time.Second), peers: []Member{active(collecting)}},
			},
			wantOwner: "a",
		},
		"a list that never arrives stops blocking after the wait": {
			self: "b",
			steps: []step{
				{now: at(time.Second), peers: []Member{activeWithoutList}},
				{now: at(time.Second + testUnitListWait - time.Millisecond), peers: []Member{activeWithoutList}},
				{now: at(time.Second + testUnitListWait), peers: []Member{activeWithoutList}},
			},
			wantOwner: "b",
		},
		"the wait counts from the first evaluation that sees the peer without a list": {
			self: "b",
			steps: []step{
				{now: at(time.Second), peers: []Member{activeWithoutList}},
				{now: at(time.Second + testUnitListWait - time.Millisecond), peers: []Member{activeWithoutList}},
			},
			wantNext: at(time.Second + testUnitListWait),
		},
		"a claim that exists continues": {
			self: "b",
			steps: []step{
				{now: at(time.Second), peers: []Member{active()}},
				{now: at(2 * time.Second), peers: []Member{active(), joining}},
			},
			wantOwner: "b",
			wantNext:  at(2*time.Second + testUnitListWait),
		},
		"the active member takes its units at once": {
			self:    "a",
			promote: true,
			steps: []step{
				{now: at(time.Second), peers: []Member{joining}},
			},
			wantOwner: "a",
			wantNext:  at(time.Second + testUnitListWait),
		},
		"the active member takes a unit its holder stopped collecting": {
			self:    "a",
			promote: true,
			steps: []step{
				{now: at(time.Second), peers: []Member{
					{
						ID:    "b",
						Role:  RoleStandby,
						Units: []AdvertisedUnit{{ID: "u"}},
					},
					joining,
				}},
			},
			wantOwner: "a",
			wantNext:  at(time.Second + testUnitListWait),
		},
		"a peer in forced standby is not waited for": {
			self: "b",
			steps: []step{{now: at(time.Second), peers: []Member{
				active(),
				{
					ID:           "h",
					Role:         RoleForcedStandby,
					UnitsMissing: true,
				},
			}}},
			wantOwner: "b",
		},
		"a peer that left the view is not waited for": {
			self: "b",
			steps: []step{
				{now: at(time.Second), peers: []Member{active(), joining}},
				{now: at(2 * time.Second), peers: []Member{active()}},
			},
			wantOwner: "b",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			core, err := New(Config{
				Self:         tc.self,
				HoldDown:     testHoldDown,
				UnitListWait: testUnitListWait,
			}, 0, testStart)
			require.NoError(t, err)
			core.SetUnits([]string{"u"})
			if tc.promote {
				core.Promote()
			}
			var d Decision
			for _, s := range tc.steps {
				d = core.Evaluate(s.now, s.peers)
			}
			u, ok := d.Unit("u")
			require.True(t, ok)
			assert.Equal(t, tc.wantOwner, u.Owner, "owner")
			assert.Equal(t, tc.wantNext, d.NextEvaluation, "next evaluation")
		})
	}
}

func TestEvaluateWithoutUnitListWait(t *testing.T) {
	core := newTestCore(t, "b", 0)
	core.SetUnits([]string{"u"})
	d := core.Evaluate(testStart.Add(time.Second), []Member{{
		ID:           "a",
		Role:         RoleActive,
		Epoch:        1,
		UnitsMissing: true,
	}})
	assert.True(t, d.Owns("u"))
	assert.True(t, d.NextEvaluation.IsZero())
}
