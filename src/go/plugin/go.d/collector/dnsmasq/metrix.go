// SPDX-License-Identifier: GPL-3.0-or-later

package dnsmasq

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// MeasureSet gauges keep missing replies as gaps even on the first poll.
// The template uses incremental dimensions for the cumulative counts.
type collectorMetrics struct {
	servers metrix.SnapshotMeasureSetGauge
	cache   metrix.SnapshotMeasureSetGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		servers: meter.MeasureSetGauge("servers", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "queries",
			},
			metrix.MeasureFieldSpec{
				Name: "failed_queries",
			},
		)),
		cache: meter.MeasureSetGauge("cache", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "hits",
			},
			metrix.MeasureFieldSpec{
				Name: "misses",
			},
			metrix.MeasureFieldSpec{
				Name: "insertions",
			},
			metrix.MeasureFieldSpec{
				Name: "evictions",
			},
			metrix.MeasureFieldSpec{
				Name: "size",
			},
		)),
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

func (r reading) sample() metrix.SampleValue {
	if !r.present {
		return math.NaN()
	}
	return float64(r.value)
}
