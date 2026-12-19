// SPDX-License-Identifier: GPL-3.0-or-later

package dnsmasq

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// collectorMetrics are measure sets of gauges: unlike counters, they can carry a gap for a statistic that dnsmasq did
// not return, also on the first poll. The template turns the cumulative counts into rates (incremental algorithm).
type collectorMetrics struct {
	servers metrix.SnapshotMeasureSetGauge
	cache   metrix.SnapshotMeasureSetGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	measureSet := func(name string, fields ...string) metrix.SnapshotMeasureSetGauge {
		specs := make([]metrix.MeasureFieldSpec, len(fields))
		for i, field := range fields {
			specs[i].Name = field
		}
		return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...))
	}

	return collectorMetrics{
		servers: measureSet("servers", "queries", "failed_queries"),
		cache:   measureSet("cache", "hits", "misses", "insertions", "evictions", "size"),
	}
}

func (m collectorMetrics) write(s statistics) {
	m.servers.ObserveFields(map[string]metrix.SampleValue{
		"queries":        s.queries.sample(),
		"failed_queries": s.failedQueries.sample(),
	})
	m.cache.ObserveFields(map[string]metrix.SampleValue{
		"hits":       s.hits.sample(),
		"misses":     s.misses.sample(),
		"insertions": s.insertions.sample(),
		"evictions":  s.evictions.sample(),
		"size":       s.cacheSize.sample(),
	})
}

// sample returns NaN, a gap, for an absent reading.
func (r reading) sample() metrix.SampleValue {
	if !r.present {
		return math.NaN()
	}
	return float64(r.value)
}
