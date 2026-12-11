// SPDX-License-Identifier: GPL-3.0-or-later

package tcpaccept

import (
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWindowRetainsDistinctListenerLifetimes(t *testing.T) {
	var window Window
	start := time.Now()
	bound := netip.MustParseAddr("0.0.0.0")
	closed := Key{NetNS: 1, Listener: 1}
	sibling := Key{NetNS: 1, Listener: 2}
	rebound := Key{NetNS: 1, Listener: 3}
	otherNamespace := Key{NetNS: 2, Listener: 1}

	firstGroups := []Group{
		{Key: closed, Address: bound, Port: 443, Count: 9},
		{Key: sibling, CgroupID: 8, Workload: "first.service", Address: bound, Port: 443, Count: 3},
	}
	first := window.Add(seal(start, start.Add(time.Second), firstGroups, 0), 0, 1)
	clear(firstGroups)
	second := window.Add(seal(first.Through, start.Add(2*time.Second), []Group{
		{Key: sibling, CgroupID: 8, Workload: "observed.service", Address: bound, Port: 443, Count: 5},
		{Key: rebound, Address: bound, Port: 443, Count: 5},
		{Key: otherNamespace, Address: bound, Port: 443, Count: 5},
	}, 2), 3, 10)

	want := []Row{
		{Key: sibling, CgroupID: 8, Workload: "observed.service", Address: bound, Port: 443,
			LatestOverflows: 5, WindowOverflows: 8, LastAffected: second.Through},
		{Key: rebound, Address: bound, Port: 443, LatestOverflows: 5, WindowOverflows: 5, LastAffected: second.Through},
		{Key: otherNamespace, Address: bound, Port: 443, LatestOverflows: 5, WindowOverflows: 5,
			LastAffected: second.Through},
		{Key: closed, Address: bound, Port: 443, WindowOverflows: 9, LastAffected: first.Through},
	}
	assert.Equal(t, want, second.Rows)
	require.Len(t, first.Rows, 2)
	assert.Equal(t, "first.service", first.Rows[1].Workload)
	assert.EqualValues(t, 3, first.Rows[1].LatestOverflows)
	assert.EqualValues(t, 15, second.LatestGrouped)
	assert.EqualValues(t, 27, second.WindowGrouped)
	assert.EqualValues(t, 2, second.WindowUnattributed)
	assert.EqualValues(t, 3, second.ObservationErrors)
	assert.Equal(t, second.Through.Add(11*time.Second), second.Expires)

	idle := window.Add(seal(second.Through, start.Add(61*time.Second), nil, 0), 3, 10)
	require.Len(t, idle.Rows, 3)
	assert.Equal(t, first.Through, idle.From)
	assert.Zero(t, idle.LatestGrouped)
	assert.EqualValues(t, 15, idle.WindowGrouped)
	assert.Equal(t, second.Through, idle.Rows[0].LastAffected)
	expired := window.Add(seal(idle.Through, start.Add(62*time.Second), nil, 0), 3, 10)
	assert.Empty(t, expired.Rows)
	assert.Zero(t, expired.WindowGrouped)
}

func TestWindowShortensRetentionForListenerChurn(t *testing.T) {
	var window Window
	start := time.Now()
	var view *View
	for poll := range 5 {
		groups := make([]Group, 1024)
		for i := range groups {
			groups[i] = Group{
				Key:     Key{NetNS: 4, Listener: 1 + uint64(poll*len(groups)+i)},
				Address: netip.IPv4Unspecified(),
				Port:    443,
				Count:   1,
			}
		}
		from := start.Add(time.Duration(poll) * time.Second)
		view = window.Add(seal(from, from.Add(time.Second), groups, 7), 12, 1)
	}
	require.Len(t, view.Rows, 4096)
	assert.True(t, view.Churn)
	assert.True(t, view.Warmup)
	assert.False(t, view.DetailGap)
	assert.Equal(t, start.Add(time.Second), view.From)
	assert.EqualValues(t, 1024, view.LatestGrouped)
	assert.EqualValues(t, 4096, view.WindowGrouped)
	assert.EqualValues(t, 28, view.WindowUnattributed)
	var latest, retained uint64
	for _, row := range view.Rows {
		assert.Greater(t, row.Listener, uint64(1024))
		latest += row.LatestOverflows
		retained += row.WindowOverflows
	}
	assert.Equal(t, view.LatestGrouped, latest)
	assert.Equal(t, view.WindowGrouped, retained)

	window.Reset()
	recovery := window.Add(seal(view.Through.Add(time.Second), view.Through.Add(2*time.Second), nil, 0), 12, 1)
	assert.True(t, recovery.SameAttachment(view))
	assert.Equal(t, recovery.LatestFrom, recovery.From)
	assert.Empty(t, recovery.Rows)
	assert.True(t, recovery.DetailGap)
	assert.False(t, recovery.Churn)
	assert.Zero(t, recovery.WindowUnattributed)
	assert.EqualValues(t, 12, recovery.ObservationErrors)
}

func seal(from, through time.Time, groups []Group, unattributed uint64) Interval {
	return Interval{
		From:         from,
		Through:      through,
		ScanStart:    through.Add(100 * time.Microsecond),
		ScanEnd:      through.Add(200 * time.Microsecond),
		Groups:       groups,
		Unattributed: unattributed,
	}
}
