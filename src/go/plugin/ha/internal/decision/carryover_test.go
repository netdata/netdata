// SPDX-License-Identifier: GPL-3.0-or-later

package decision

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFromSnapshot(t *testing.T) {
	cfg := Config{
		Self:     "a",
		HoldDown: testHoldDown,
	}
	lifetime := testHoldDown / 2

	// activeSnapshot is the state of "a" after it took over alone and owned unit "u".
	activeSnapshot := func(t *testing.T) (Snapshot, time.Time) {
		core, err := New(cfg, 4, testStart)
		require.NoError(t, err)
		core.SetUnits([]string{"u"})
		stop := testStart.Add(testHoldDown)
		d := core.Evaluate(stop, nil)
		require.Equal(t, RoleActive, d.Self.Role)
		require.True(t, d.Owns("u"))
		return core.Snapshot(stop), stop
	}

	tests := map[string]struct {
		startAfter    time.Duration
		cfg           Config
		peers         []Member
		want          Member
		wantContinued bool
		wantErr       bool
	}{
		"within the lifetime an active member stays active with its epoch and claims": {
			startAfter:    lifetime - time.Millisecond,
			cfg:           cfg,
			wantContinued: true,
			want: Member{
				ID:    "a",
				Role:  RoleActive,
				Epoch: 5,
				Units: []AdvertisedUnit{{ID: "u", Collecting: true}},
			},
		},
		"at the lifetime it starts pending, keeps its epoch, and claims nothing": {
			startAfter: lifetime,
			cfg:        cfg,
			want: Member{
				ID:    "a",
				Role:  RolePending,
				Epoch: 5,
				Units: []AdvertisedUnit{{ID: "u"}},
			},
		},
		"a shorter successor hold-down shortens the lifetime": {
			startAfter: testHoldDown / 4,
			cfg: Config{
				Self:     "a",
				HoldDown: testHoldDown / 2,
			},
			want: Member{
				ID:    "a",
				Role:  RolePending,
				Epoch: 5,
				Units: []AdvertisedUnit{{ID: "u"}},
			},
		},
		"an expired member does not fight the member that took over": {
			startAfter: testHoldDown,
			cfg:        cfg,
			peers: []Member{{
				ID:    "b",
				Role:  RoleActive,
				Epoch: 6,
			}},
			// The active member lacks "u", so "a" collects it as its only holder.
			want: Member{
				ID:    "a",
				Role:  RoleStandby,
				Epoch: 5,
				Units: []AdvertisedUnit{{ID: "u", Collecting: true}},
			},
		},
		"another member's snapshot is refused": {
			cfg: Config{
				Self:     "b",
				HoldDown: testHoldDown,
			},
			wantErr: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			snapshot, stop := activeSnapshot(t)
			now := stop.Add(tc.startAfter)
			core, continued, err := FromSnapshot(tc.cfg, snapshot, now)
			assert.Equal(t, tc.wantContinued, continued)
			if tc.wantErr {
				assert.Error(t, err)
				assert.Nil(t, core)
				return
			}
			require.NoError(t, err)
			// The leases are the caller's and outlive the runtime: it sets the same units again.
			core.SetUnits([]string{"u"})
			d := core.Evaluate(now, tc.peers)
			assert.Equal(t, tc.want, d.Self)
			assert.False(t, d.PersistEpoch)
		})
	}
}

func TestFromSnapshotKeepsHighestEpochSeen(t *testing.T) {
	cfg := Config{
		Self:     "a",
		HoldDown: testHoldDown,
	}
	core, err := New(cfg, 1, testStart)
	require.NoError(t, err)
	core.Evaluate(testStart, []Member{{
		ID:    "b",
		Role:  RolePending,
		Epoch: 9,
	}})
	snapshot := core.Snapshot(testStart)
	assert.Equal(t, uint64(1), snapshot.Epoch())

	// Started from the snapshot after the lifetime with no peer visible, the member takes over above the epoch it saw
	// before.
	next, _, err := FromSnapshot(cfg, snapshot, testStart.Add(testHoldDown))
	require.NoError(t, err)
	d := next.Evaluate(testStart.Add(3*testHoldDown), nil)
	assert.Equal(t, RoleActive, d.Self.Role)
	assert.Equal(t, uint64(10), d.Self.Epoch)
	assert.True(t, d.PersistEpoch)
}

// A pending member continued from a snapshot waits a full hold-down from its start: its first evaluation comes before
// it sees any peer, so the time it waited before the stop cannot let it take over blind.
func TestFromSnapshotPendingMemberWaitsAgain(t *testing.T) {
	cfg := Config{
		Self:     "a",
		HoldDown: testHoldDown,
	}
	core, err := New(cfg, 4, testStart)
	require.NoError(t, err)
	stop := testStart.Add(testHoldDown - time.Millisecond)
	require.Equal(t, RolePending, core.Evaluate(stop, nil).Self.Role)
	snapshot := core.Snapshot(stop)

	start := stop.Add(10 * time.Millisecond)
	next, _, err := FromSnapshot(cfg, snapshot, start)
	require.NoError(t, err)
	assert.Equal(t, Decision{
		Self: Member{
			ID:    "a",
			Role:  RolePending,
			Epoch: 4,
		},
		Units:          []Unit{},
		NextEvaluation: start.Add(testHoldDown),
	}, next.Evaluate(start, nil))
}

func TestFromSnapshotKeepsHold(t *testing.T) {
	cfg := Config{
		Self:     "a",
		HoldDown: testHoldDown,
	}
	tests := map[string]struct {
		startAfter time.Duration
	}{
		"within the lifetime": {startAfter: time.Millisecond},
		"after the lifetime":  {startAfter: testHoldDown},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			core, err := New(cfg, 4, testStart)
			require.NoError(t, err)
			core.SetUnits([]string{"u"})
			core.Hold()
			stop := testStart.Add(time.Second)
			require.Equal(t, RoleForcedStandby, core.Evaluate(stop, nil).Self.Role)
			snapshot := core.Snapshot(stop)

			now := stop.Add(tc.startAfter)
			next, _, err := FromSnapshot(cfg, snapshot, now)
			require.NoError(t, err)
			next.SetUnits([]string{"u"})
			assert.True(t, next.Held())
			assert.Equal(t, Decision{
				Self: Member{
					ID:    "a",
					Role:  RoleForcedStandby,
					Epoch: 4,
				},
				Units: []Unit{{ID: "u", Candidates: []string{}}},
			}, next.Evaluate(now, nil))
		})
	}
}
