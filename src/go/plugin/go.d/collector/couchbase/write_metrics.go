// SPDX-License-Identifier: GPL-3.0-or-later

package couchbase

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// write records the basic stats of the buckets of one poll.
func (m bucketMetrics) write(buckets []bucket) {
	// Quota and operations keep thousandths: their charts divide by 1000.
	const precision = 1000

	for _, b := range buckets {
		stats := b.BasicStats
		labels := m.meter.LabelSet(metrix.Label{
			Key:   "bucket",
			Value: b.Name,
		})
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
}
