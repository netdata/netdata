// SPDX-License-Identifier: GPL-3.0-or-later

package decision

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResume(t *testing.T) {
	cfg := Config{
		Self:     "a",
		HoldDown: testHoldDown,
		LeaseTTL: time.Minute,
	}
	lifetime := testHoldDown / 2

	// activeSnapshot is the state of "a" after it took over alone and owned unit "u".
	activeSnapshot := func(t *testing.T) (Snapshot, time.Time) {
		core, err := New(cfg, 4, testStart)
		require.NoError(t, err)
		core.Lease("u", testStart)
		stop := testStart.Add(testHoldDown)
		d := core.Evaluate(stop, nil)
		require.Equal(t, StateActive, d.Self.State)
		require.True(t, d.Owns("u"))
		return core.Snapshot(stop), stop
	}

	tests := map[string]struct {
		resumeAfter time.Duration
		cfg         Config
		peers       []Member
		want        Member
		wantErr     bool
	}{
		"within the lifetime an active member stays active with its epoch and claims": {
			resumeAfter: lifetime - time.Millisecond,
			cfg:         cfg,
			want: Member{
				ID:    "a",
				State: StateActive,
				Epoch: 5,
				Units: []HeldUnit{{ID: "u", Collecting: true}},
			},
		},
		"at the lifetime it starts pending, keeps its epoch and lease, and claims nothing": {
			resumeAfter: lifetime,
			cfg:         cfg,
			want: Member{
				ID:    "a",
				State: StatePending,
				Epoch: 5,
				Units: []HeldUnit{{ID: "u"}},
			},
		},
		"a shorter successor hold-down shortens the lifetime": {
			resumeAfter: testHoldDown / 4,
			cfg: Config{
				Self:     "a",
				HoldDown: testHoldDown / 2,
				LeaseTTL: time.Minute,
			},
			want: Member{
				ID:    "a",
				State: StatePending,
				Epoch: 5,
				Units: []HeldUnit{{ID: "u"}},
			},
		},
		"an expired member does not fight the member that took over": {
			resumeAfter: testHoldDown,
			cfg:         cfg,
			peers: []Member{{
				ID:    "b",
				State: StateActive,
				Epoch: 6,
			}},
			// The active member lacks "u", so "a" collects it as its only holder.
			want: Member{
				ID:    "a",
				State: StateStandby,
				Epoch: 5,
				Units: []HeldUnit{{ID: "u", Collecting: true}},
			},
		},
		"another member's snapshot is refused": {
			cfg: Config{
				Self:     "b",
				HoldDown: testHoldDown,
				LeaseTTL: time.Minute,
			},
			wantErr: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			snapshot, stop := activeSnapshot(t)
			now := stop.Add(tc.resumeAfter)
			core, err := Resume(tc.cfg, snapshot, now)
			if tc.wantErr {
				assert.Error(t, err)
				assert.Nil(t, core)
				return
			}
			require.NoError(t, err)
			d := core.Evaluate(now, tc.peers)
			assert.Equal(t, tc.want, d.Self)
			assert.False(t, d.PersistEpoch)
		})
	}
}

func TestResumeKeepsHighestEpochSeen(t *testing.T) {
	cfg := Config{
		Self:     "a",
		HoldDown: testHoldDown,
		LeaseTTL: time.Minute,
	}
	core, err := New(cfg, 1, testStart)
	require.NoError(t, err)
	core.Evaluate(testStart, []Member{{
		ID:    "b",
		State: StatePending,
		Epoch: 9,
	}})
	snapshot := core.Snapshot(testStart)
	assert.Equal(t, uint64(1), snapshot.Epoch())

	// Resumed after the lifetime with no peer visible, the member takes over above the epoch it saw before.
	resumed, err := Resume(cfg, snapshot, testStart.Add(testHoldDown))
	require.NoError(t, err)
	d := resumed.Evaluate(testStart.Add(3*testHoldDown), nil)
	assert.Equal(t, StateActive, d.Self.State)
	assert.Equal(t, uint64(10), d.Self.Epoch)
	assert.True(t, d.PersistEpoch)
}
