// SPDX-License-Identifier: GPL-3.0-or-later

package couchbase

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// bucketFields are the basic stats of a bucket that the charts show.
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

// bucketMetrics holds one series of basic stats per bucket, labeled by the bucket name.
type bucketMetrics struct {
	meter metrix.SnapshotMeter
	stats metrix.SnapshotMeasureSetGauge
}

func newBucketMetrics(store metrix.CollectorStore) bucketMetrics {
	meter := store.Write().SnapshotMeter("")
	return bucketMetrics{
		meter: meter,
		stats: meter.MeasureSetGauge("bucket", metrix.WithMeasureSetFields(bucketFields[:]...)),
	}
}
