// SPDX-License-Identifier: GPL-3.0-or-later

package couchbase

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type bucketMetrics struct {
	meter metrix.SnapshotMeter
	stats metrix.SnapshotMeasureSetGauge
}

var bucketFields = [...]metrix.MeasureFieldSpec{
	{Name: "quota_percent_used"},
	{Name: "ops_per_sec"},
	{Name: "disk_fetches"},
	{Name: "item_count"},
	{Name: "disk_used"},
	{Name: "data_used"},
	{Name: "mem_used"},
	{Name: "vb_active_num_non_resident"},
}

func newBucketMetrics(store metrix.CollectorStore) bucketMetrics {
	meter := store.Write().SnapshotMeter("")
	return bucketMetrics{
		meter: meter,
		stats: meter.MeasureSetGauge("bucket", metrix.WithMeasureSetFields(bucketFields[:]...)),
	}
}

func (m bucketMetrics) observe(name string, stats *basicStats) {
	labels := m.meter.LabelSet(metrix.Label{Key: "bucket", Value: name})
	if stats == nil {
		var gaps [len(bucketFields)]metrix.SampleValue
		for i := range gaps {
			gaps[i] = math.NaN()
		}
		m.stats.ObservePoint(metrix.MeasureSetPoint{Values: gaps[:]}, labels)
		return
	}

	// Quota and operations retain the thousandths used by their chart divisors.
	const precision = 1000
	m.stats.ObserveFields(map[string]metrix.SampleValue{
		"quota_percent_used":         stats.QuotaPercentUsed * precision,
		"ops_per_sec":                stats.OpsPerSec * precision,
		"disk_fetches":               stats.DiskFetches,
		"item_count":                 stats.ItemCount,
		"disk_used":                  stats.DiskUsed,
		"data_used":                  stats.DataUsed,
		"mem_used":                   stats.MemUsed,
		"vb_active_num_non_resident": stats.VbActiveNumNonResident,
	}, labels)
}
