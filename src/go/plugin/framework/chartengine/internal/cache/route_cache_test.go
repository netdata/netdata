// SPDX-License-Identifier: GPL-3.0-or-later

package cache

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func TestRouteCache(t *testing.T) {
	tests := map[string]struct {
		run func(t *testing.T)
	}{
		"stores positive and negative entries": {
			run: func(t *testing.T) {
				rc := NewRouteCache[string]()

				a := metrix.SeriesIdentity{ID: "a", Hash64: 1}
				b := metrix.SeriesIdentity{ID: "b", Hash64: 1}

				rc.Store(a, metrix.FlattenRoleNone, 1, 1, []string{"chart-a"})
				rc.Store(b, metrix.FlattenRoleNone, 1, 1, nil)

				valsA, ok := rc.Lookup(a, metrix.FlattenRoleNone, 1, 1)
				assert.True(t, ok)
				assert.Equal(t, []string{"chart-a"}, valsA)

				valsB, ok := rc.Lookup(b, metrix.FlattenRoleNone, 1, 1)
				assert.True(t, ok)
				assert.Nil(t, valsB)
			},
		},
		"revision mismatch misses": {
			run: func(t *testing.T) {
				rc := NewRouteCache[string]()
				id := metrix.SeriesIdentity{ID: "a", Hash64: 1}
				rc.Store(id, metrix.FlattenRoleNone, 1, 1, []string{"chart-a"})

				_, ok := rc.Lookup(id, metrix.FlattenRoleNone, 2, 2)
				assert.False(t, ok)
			},
		},
		"revision mismatch does not retain stale entry in same build": {
			run: func(t *testing.T) {
				rc := NewRouteCache[string]()
				id := metrix.SeriesIdentity{ID: "a", Hash64: 2}
				rc.Store(id, metrix.FlattenRoleNone, 1, 1, []string{"chart-a"})

				_, ok := rc.Lookup(id, metrix.FlattenRoleNone, 2, 2)
				assert.False(t, ok)

				stats := rc.RetainSeen(2)
				assert.Equal(t, 1, stats.EntriesBefore)
				assert.Equal(t, 0, stats.EntriesAfter)
				assert.Equal(t, 1, stats.Pruned)
				assert.True(t, stats.FullDrop)
			},
		},
		"retain prunes by seen build sequence": {
			run: func(t *testing.T) {
				rc := NewRouteCache[string]()
				a := metrix.SeriesIdentity{ID: "a", Hash64: 10}
				b := metrix.SeriesIdentity{ID: "b", Hash64: 11}
				c := metrix.SeriesIdentity{ID: "c", Hash64: 12}

				rc.Store(a, metrix.FlattenRoleNone, 1, 1, []string{"chart-a"})
				rc.Store(b, metrix.FlattenRoleNone, 1, 1, []string{"chart-b"})
				rc.Store(c, metrix.FlattenRoleNone, 1, 1, nil)

				rc.MarkSeenIfPresent(a, 2)
				rc.MarkSeenIfPresent(c, 2)
				stats := rc.RetainSeen(2)
				assert.Equal(t, 3, stats.EntriesBefore)
				assert.Equal(t, 2, stats.EntriesAfter)
				assert.Equal(t, 1, stats.Pruned)
				assert.False(t, stats.FullDrop)

				_, ok := rc.Lookup(a, metrix.FlattenRoleNone, 1, 2)
				assert.True(t, ok)
				_, ok = rc.Lookup(b, metrix.FlattenRoleNone, 1, 2)
				assert.False(t, ok)
				_, ok = rc.Lookup(c, metrix.FlattenRoleNone, 1, 2)
				assert.True(t, ok)
			},
		},
		"retain full-drops when no entries seen in build": {
			run: func(t *testing.T) {
				rc := NewRouteCache[string]()
				a := metrix.SeriesIdentity{ID: "a", Hash64: 20}
				b := metrix.SeriesIdentity{ID: "b", Hash64: 21}
				rc.Store(a, metrix.FlattenRoleNone, 1, 1, []string{"chart-a"})
				rc.Store(b, metrix.FlattenRoleNone, 1, 1, []string{"chart-b"})

				stats := rc.RetainSeen(2)
				assert.Equal(t, 2, stats.EntriesBefore)
				assert.Equal(t, 0, stats.EntriesAfter)
				assert.Equal(t, 2, stats.Pruned)
				assert.True(t, stats.FullDrop)

				_, ok := rc.Lookup(a, metrix.FlattenRoleNone, 1, 2)
				assert.False(t, ok)
				_, ok = rc.Lookup(b, metrix.FlattenRoleNone, 1, 2)
				assert.False(t, ok)
			},
		},
		"stale build sequence is ignored for store and retain": {
			run: func(t *testing.T) {
				rc := NewRouteCache[string]()
				a := metrix.SeriesIdentity{ID: "a", Hash64: 30}
				b := metrix.SeriesIdentity{ID: "b", Hash64: 31}
				c := metrix.SeriesIdentity{ID: "c", Hash64: 32}

				rc.Store(a, metrix.FlattenRoleNone, 1, 1, []string{"chart-a"})
				rc.Store(b, metrix.FlattenRoleNone, 1, 1, []string{"chart-b"})
				rc.MarkSeenIfPresent(a, 2)
				rc.Store(c, metrix.FlattenRoleNone, 1, 1, []string{"chart-c"})

				stats := rc.RetainSeen(1)
				assert.Equal(t, 2, stats.EntriesBefore)
				assert.Equal(t, 2, stats.EntriesAfter)
				assert.Equal(t, 0, stats.Pruned)
				assert.False(t, stats.FullDrop)

				_, ok := rc.Lookup(c, metrix.FlattenRoleNone, 1, 2)
				assert.False(t, ok)

				stats = rc.RetainSeen(2)
				assert.Equal(t, 2, stats.EntriesBefore)
				assert.Equal(t, 1, stats.EntriesAfter)
				assert.Equal(t, 1, stats.Pruned)
				assert.False(t, stats.FullDrop)

				_, ok = rc.Lookup(a, metrix.FlattenRoleNone, 1, 2)
				assert.True(t, ok)
				_, ok = rc.Lookup(b, metrix.FlattenRoleNone, 1, 2)
				assert.False(t, ok)
			},
		},
		"role changes invalidate cached misses and replace the old binding": {
			run: func(t *testing.T) {
				rc := NewRouteCache[string]()
				id := metrix.SeriesIdentity{ID: "a", Hash64: 1}
				rc.Store(id, metrix.FlattenRoleNone, 1, 1, nil)
				_, hit := rc.Lookup(id, metrix.FlattenRoleSummaryQuantile, 1, 2)
				assert.False(t, hit)

				rc.Store(id, metrix.FlattenRoleSummaryQuantile, 1, 2, []string{"median"})
				got, hit := rc.Lookup(id, metrix.FlattenRoleSummaryQuantile, 1, 2)
				assert.True(t, hit)
				assert.Equal(t, []string{"median"}, got)
				_, hit = rc.Lookup(id, metrix.FlattenRoleNone, 1, 2)
				assert.False(t, hit)
				assert.Equal(t, 1, rc.RetainSeen(2).EntriesAfter)
			},
		},
		"retainSeenEntries clears truncated tail references": {
			run: func(t *testing.T) {
				bucket := []routeCacheEntry[string]{
					{
						seriesID:      "a",
						revision:      1,
						values:        []string{"chart-a"},
						lastSeenBuild: 2,
					},
					{
						seriesID:      "b",
						role:          metrix.FlattenRoleHistogramBucket,
						revision:      1,
						values:        []string{"chart-b"},
						lastSeenBuild: 1,
					},
				}

				kept := retainSeenEntries(bucket, 2)
				assert.Len(t, kept, 1)
				assert.Equal(t, metrix.SeriesID("a"), kept[0].seriesID)
				assert.Empty(t, bucket[1].seriesID)
				assert.Zero(t, bucket[1].role)
				assert.Zero(t, bucket[1].revision)
				assert.Nil(t, bucket[1].values)
				assert.Zero(t, bucket[1].lastSeenBuild)
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, tc.run)
	}
}
