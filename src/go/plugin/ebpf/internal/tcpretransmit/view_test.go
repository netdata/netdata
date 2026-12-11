// SPDX-License-Identifier: GPL-3.0-or-later

package tcpretransmit

import (
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWindowRetainsMinuteWithRecurringKeys(t *testing.T) {
	var window Window
	start := time.Now()
	groups := testGroups(1, 1024, 2)
	var view *View
	for i := 1; i <= 65; i++ {
		interval := seal(start.Add(time.Duration(i-1)*time.Second), start.Add(time.Duration(i)*time.Second), groups, 7)
		view = window.Add(interval, 5, 1)
		assert.Equal(t, i < 60, view.Warmup)
		assert.False(t, view.Churn)
		assert.False(t, view.Cadence)
	}
	assert.Equal(t, start.Add(5*time.Second), view.From)
	assert.Equal(t, start.Add(64*time.Second), view.LatestFrom)
	assert.Equal(t, 65*time.Second, view.Through.Sub(start))
	assert.Equal(t, 2*time.Second, view.Expires.Sub(view.Through))
	assert.Len(t, window.intervals, 60)
	assert.Len(t, view.Rows, 1024)
	assert.EqualValues(t, 2*1024, view.LatestGrouped)
	assert.EqualValues(t, 2*1024*60, view.WindowGrouped)
	assert.EqualValues(t, 7, view.LatestUnattributed)
	assert.EqualValues(t, 7*60, view.WindowUnattributed)
	assert.EqualValues(t, 5, view.Untracked)
	assertGroupedSums(t, view)
}

func TestWindowRetainsOnlyVerifiedWorkloadNames(t *testing.T) {
	var window Window
	start := time.Now()
	from := start
	add := func(second int, workload string) Row {
		t.Helper()
		through := start.Add(time.Duration(second) * time.Second)
		groups := testGroups(1, 1, 2)
		groups[0].Workload = workload
		view := window.Add(seal(from, through, groups, 0), 0, 1)
		from = through
		require.Len(t, view.Rows, 1)
		return view.Rows[0]
	}

	assert.Equal(t, "api", add(1, "api").Workload)
	assert.Equal(t, "api", add(2, "").Workload)
	assert.Equal(t, "renamed", add(3, "renamed").Workload)
	assert.Equal(t, "renamed", add(61, "").Workload)
	row := add(63, "")
	assert.Empty(t, row.Workload, "the last verified name has left the window")
	assert.EqualValues(t, 4, row.WindowSegments)
	assert.EqualValues(t, 2, row.LatestSegments)
}

func TestWindowChurnDropsOldestWholeIntervals(t *testing.T) {
	var window Window
	start := time.Now()
	var view *View
	for i := 1; i <= 8; i++ {
		groups := testGroups(uint64(i-1)*1024, 1024, uint64(i))
		interval := seal(start.Add(time.Duration(i-1)*time.Second), start.Add(time.Duration(i)*time.Second), groups,
			uint64(i))
		view = window.Add(interval, 13, 1)
		assert.Equal(t, i > 4, view.Churn)
		require.LessOrEqual(t, len(view.Rows), 4096)
		assertGroupedSums(t, view)
	}
	require.Len(t, view.Rows, 4096)
	assert.Equal(t, start.Add(4*time.Second), view.From)
	assert.EqualValues(t, 1024*(5+6+7+8), view.WindowGrouped)
	assert.EqualValues(t, 5+6+7+8, view.WindowUnattributed)
	assert.EqualValues(t, 8, view.LatestUnattributed)
	assert.EqualValues(t, 7*1024, view.Rows[0].CgroupID)
	assert.EqualValues(t, 4*1024+1023, view.Rows[len(view.Rows)-1].CgroupID)

	// An idle poll longer than a minute is still the latest interval.
	idle := window.Add(seal(view.Through, view.Through.Add(65*time.Second), nil, 0), 13, 1)
	assert.Equal(t, view.Through, idle.From)
	assert.Empty(t, idle.Rows)
	assert.Zero(t, idle.WindowGrouped)
	assert.Zero(t, idle.WindowUnattributed)
	assert.EqualValues(t, 13, idle.Untracked)
	assert.False(t, idle.Churn)
	assert.False(t, idle.Warmup)
	assert.True(t, idle.Cadence)
}

func TestWindowPollIntervalCap(t *testing.T) {
	var window Window
	start := time.Now()
	var view *View
	for i := 1; i <= 61; i++ {
		interval := seal(start.Add(time.Duration(i-1)*500*time.Millisecond), start.Add(time.Duration(i)*500*time.Millisecond),
			nil, 1)
		view = window.Add(interval, 0, 1)
	}
	assert.Len(t, window.intervals, 60)
	assert.Equal(t, start.Add(500*time.Millisecond), view.From)
	assert.EqualValues(t, 60, view.WindowUnattributed)
	assert.True(t, view.Cadence)
	assert.False(t, view.Churn)
}

func TestWindowRanksByLatestThenWindowThenIdentity(t *testing.T) {
	var window Window
	start := time.Now()
	k1 := Key{CgroupID: 1, NetNS: 1, Address: netip.MustParseAddr("192.0.2.1"), Port: 80}
	k2 := Key{CgroupID: 2, NetNS: 1, Address: netip.MustParseAddr("::ffff:192.0.2.1"), Port: 80}
	k3 := Key{CgroupID: 2, NetNS: 1, Address: netip.MustParseAddr("fe80::1"), Port: 80, Scope: 3}
	k4 := k3
	k4.Scope = 4
	k5 := Key{CgroupID: 3, NetNS: 1, Address: netip.MustParseAddr("192.0.2.1"), Port: 80}
	oldGroups := []Group{{Key: k1, Count: 100}, {Key: k2, Workload: "old-name", Count: 7}}
	first := window.Add(seal(start, start.Add(time.Second), oldGroups, 0), 0, 1)
	clear(oldGroups)
	newGroups := []Group{
		{Key: k4, Count: 5}, {Key: k3, Count: 5}, {Key: k2, Workload: "renamed", Count: 5}, {Key: k5, Count: 6},
	}
	second := window.Add(seal(first.Through, first.Through.Add(time.Second), newGroups, 0), 0, 1)
	require.Len(t, second.Rows, 5)
	gotOrder := make([]Key, 0, len(second.Rows))
	for _, row := range second.Rows {
		gotOrder = append(gotOrder, row.Key)
	}
	assert.Equal(t, []Key{k5, k2, k3, k4, k1}, gotOrder)
	assert.Equal(t, "renamed", second.Rows[1].Workload)
	assert.EqualValues(t, 12, second.Rows[1].WindowSegments)
	assert.Zero(t, second.Rows[4].LatestSegments)
	assert.Equal(t, first.Through, second.Rows[4].LastAffected)
	assert.Equal(t, "old-name", first.Rows[1].Workload)
	assert.EqualValues(t, 7, first.Rows[1].LatestSegments)
	assertGroupedSums(t, second)

	idle := window.Add(seal(second.Through, second.Through.Add(time.Second), nil, 0), 0, 1)
	assert.Zero(t, idle.LatestGrouped)
	assert.Equal(t, second.WindowGrouped, idle.WindowGrouped)
	require.Len(t, idle.Rows, 5)
	assert.Equal(t, k1, idle.Rows[0].Key)
	assertGroupedSums(t, idle)
}

func TestWindowAdjacentLatePollAndRecovery(t *testing.T) {
	var window Window
	start := time.Now()
	first := window.Add(seal(start, start.Add(time.Second), testGroups(1, 1, 4), 2), 0, 1)
	late := window.Add(seal(first.Through, first.Through.Add(4*time.Second), testGroups(2, 1, 7), 3), 5, 1)
	assert.Equal(t, first.From, late.From)
	assert.Equal(t, 4*time.Second, late.Through.Sub(late.LatestFrom))
	assert.False(t, late.DetailGap)
	assert.EqualValues(t, 11, late.WindowGrouped)
	assert.EqualValues(t, 5, late.WindowUnattributed)

	window.Reset()
	recovery := window.Add(seal(late.Through.Add(time.Second), late.Through.Add(2*time.Second), nil, 1), 5, 1)
	assert.True(t, recovery.DetailGap)
	assert.True(t, recovery.SameAttachment(late))
	assert.Equal(t, recovery.LatestFrom, recovery.From)
	assert.Empty(t, recovery.Rows)
	assert.EqualValues(t, 1, recovery.WindowUnattributed)
	assert.EqualValues(t, 5, recovery.Untracked)

	next := window.Add(seal(recovery.Through, recovery.LatestFrom.Add(time.Minute), nil, 0), 5, 60)
	assert.False(t, next.DetailGap)
	assert.False(t, next.Warmup)
	assert.EqualValues(t, 1, next.WindowUnattributed)

	// A discontinuity must drop the suffix even if the caller did not reset the window.
	broken := window.Add(seal(next.Through.Add(time.Second), next.Through.Add(2*time.Second), nil, 0), 5, 1)
	assert.True(t, broken.DetailGap)
	assert.Zero(t, broken.WindowUnattributed)
	assert.True(t, late.SameAttachment(broken))

	window = Window{}
	restarted := window.Add(seal(next.Through, next.Through.Add(time.Second), nil, 0), 0, 1)
	assert.False(t, late.SameAttachment(restarted))
	assert.False(t, restarted.DetailGap)
	assert.True(t, restarted.Warmup)
	assert.Zero(t, restarted.Untracked)
}

func TestViewFreshnessStartsAtCut(t *testing.T) {
	var window Window
	now := time.Now()
	interval := seal(now.Add(-20*time.Second), now.Add(-4*time.Second), nil, 0)
	interval.ScanEnd = now
	view := window.Add(interval, 0, 1)
	age, fresh := view.SampleAge()
	assert.GreaterOrEqual(t, age, 4*time.Second)
	assert.False(t, fresh)
	assert.Equal(t, interval.Through.Add(2*time.Second), view.Expires)
	_, fresh = window.Add(seal(interval.Through, now, nil, 0), 0, 10).SampleAge()
	assert.True(t, fresh)
}

func seal(from, through time.Time, groups []Group, unattributed uint64) Interval {
	return Interval{
		From:         from,
		Through:      through,
		ScanStart:    through.Add(100 * time.Microsecond),
		ScanEnd:      through.Add(400 * time.Microsecond),
		Groups:       groups,
		Unattributed: unattributed,
	}
}

func testGroups(first uint64, size int, count uint64) []Group {
	groups := make([]Group, size)
	for i := range groups {
		groups[i] = Group{
			Key:   Key{CgroupID: first + uint64(i), NetNS: 1, Address: netip.MustParseAddr("192.0.2.1"), Port: 443},
			Count: count,
		}
	}
	return groups
}

func assertGroupedSums(t *testing.T, view *View) {
	t.Helper()
	var latest, window uint64
	for _, row := range view.Rows {
		latest += row.LatestSegments
		window += row.WindowSegments
	}
	assert.Equal(t, view.LatestGrouped, latest)
	assert.Equal(t, view.WindowGrouped, window)
}
