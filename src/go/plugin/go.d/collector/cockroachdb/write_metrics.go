// SPDX-License-Identifier: GPL-3.0-or-later

package cockroachdb

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/prometheus"
)

// write publishes one scrape. Metrics that the node did not report are not written, which leaves gaps.
func (mx *collectorMetrics) write(series prometheus.Series) {
	mx.writeReported(series)
	mx.writeCapacity(series)
	mx.writeBlockCacheHitRate(series)
	mx.writeActiveReplicas(series)
}

func (mx *collectorMetrics) writeReported(series prometheus.Series) {
	for name, gauge := range mx.gauges {
		if value, ok := sumStores(series, name); ok {
			gauge.Observe(value)
		}
	}
	for name, fraction := range mx.fractions {
		if value, ok := sumStores(series, name); ok {
			observeFraction(fraction.gauge, value*fraction.factor)
		}
	}
	for name, counter := range mx.counters {
		if value, ok := sumStores(series, name); ok {
			counter.ObserveTotal(value)
		}
	}
}

// writeCapacity splits the disk capacity into usable by CockroachDB (used by it or available to it) and unusable.
func (mx *collectorMetrics) writeCapacity(series prometheus.Series) {
	available, hasAvailable := sumStores(series, "capacity_available")
	used, hasUsed := sumStores(series, "capacity_used")
	if !hasAvailable || !hasUsed {
		return
	}
	usable := available + used
	observe(mx.usableCapacity, usable)
	observeFraction(mx.usableCapacityUsedPercent, percentage(used, usable))

	total, hasTotal := sumStores(series, "capacity")
	if !hasTotal {
		return
	}
	unusable := total - usable
	observe(mx.unusableCapacity, unusable)
	observeFraction(mx.capacityUsedPercent, percentage(unusable+used, total))
}

func (mx *collectorMetrics) writeBlockCacheHitRate(series prometheus.Series) {
	hits, hasHits := sumStores(series, "rocksdb_block_cache_hits")
	misses, hasMisses := sumStores(series, "rocksdb_block_cache_misses")
	if hasHits && hasMisses {
		observeFraction(mx.blockCacheHitRate, percentage(hits, hits+misses))
	}
}

func (mx *collectorMetrics) writeActiveReplicas(series prometheus.Series) {
	total, hasTotal := sumStores(series, "replicas")
	quiescent, hasQuiescent := sumStores(series, "replicas_quiescent")
	if hasTotal && hasQuiescent {
		observe(mx.activeReplicas, total-quiescent)
	}
}

// sumStores returns the node's value of a metric. A node reports many metrics once per store.
func sumStores(series prometheus.Series, name string) (float64, bool) {
	samples := series.FindByName(name)
	if len(samples) == 0 {
		return 0, false
	}
	var sum float64
	for _, sample := range samples {
		sum += sample.Value
	}
	return sum, isFinite(sum)
}

func percentage(part, total float64) float64 {
	if total == 0 {
		return 0
	}
	return part / total * 100
}

// observeFraction keeps the decimals that charts.yaml restores with a divisor: chart values are integers.
func observeFraction(gauge metrix.SnapshotGauge, value float64) {
	observe(gauge, math.Round(value*precision))
}

// observe leaves a gap for a value that is not finite. The endpoint can report such values, and the store panics on them.
func observe(gauge metrix.SnapshotGauge, value float64) {
	if isFinite(value) {
		gauge.Observe(value)
	}
}

func isFinite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}
