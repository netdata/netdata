// SPDX-License-Identifier: GPL-3.0-or-later

package cachestat

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/cachemetrics"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/cachestat"
)

type collectorMetrics struct {
	ratio metrix.SnapshotGauge
	dirty metrix.SnapshotCounter
	hits  metrix.SnapshotCounter
	miss  metrix.SnapshotCounter
}

func newCollectorMetrics(meter metrix.SnapshotMeter) collectorMetrics {
	return collectorMetrics{
		ratio: meter.Gauge("page_cache_hit_ratio"),
		dirty: meter.Counter("page_cache_dirty"),
		hits:  meter.Counter("page_cache_hits"),
		miss:  meter.Counter("page_cache_misses"),
	}
}

func (m collectorMetrics) observe(ratio int, totals cacheTotals) {
	m.ratio.Observe(metrix.SampleValue(ratio))
	m.dirty.ObserveTotal(metrix.SampleValue(totals.dirty))
	m.hits.ObserveTotal(metrix.SampleValue(totals.hits))
	m.miss.ObserveTotal(metrix.SampleValue(totals.misses))
}

type cacheTotals struct {
	dirty  uint64
	hits   uint64
	misses uint64
}

type cacheActivity struct {
	previous native.Snapshot
	totals   cacheTotals
}

func (s *cacheActivity) update(current native.Snapshot) (int, cacheTotals) {
	var delta native.Snapshot
	addDeltas(&delta, current, s.previous, nonNegativeDiff)
	ratio, interval := pageCacheActivity(delta)
	s.totals.dirty += interval.dirty
	s.totals.hits += interval.hits
	s.totals.misses += interval.misses
	s.previous = current
	return ratio, s.totals
}

func addDeltas(sum *native.Snapshot, current, previous native.Snapshot, diff func(uint64, uint64) uint64) {
	sum.MarkPageAccessed += diff(current.MarkPageAccessed, previous.MarkPageAccessed)
	sum.MarkBufferDirty += diff(current.MarkBufferDirty, previous.MarkBufferDirty)
	sum.AddToPageCacheLru += diff(current.AddToPageCacheLru, previous.AddToPageCacheLru)
	sum.AccountPageDirtied += diff(current.AccountPageDirtied, previous.AccountPageDirtied)
}

func pageCacheActivity(delta native.Snapshot) (int, cacheTotals) {
	// Subtract write-side activity, then bound misses by total accesses.
	total := nonNegativeDiff(delta.MarkPageAccessed, delta.MarkBufferDirty)
	misses := min(nonNegativeDiff(delta.AddToPageCacheLru, delta.AccountPageDirtied), total)
	hits := total - misses
	ratio := cachemetrics.HitRatio(total, misses, 100)
	return ratio, cacheTotals{dirty: delta.MarkBufferDirty, hits: hits, misses: misses}
}

func nonNegativeDiff(current, previous uint64) uint64 {
	if current < previous {
		return 0
	}
	return current - previous
}
