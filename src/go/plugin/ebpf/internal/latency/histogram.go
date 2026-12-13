// SPDX-License-Identifier: GPL-3.0-or-later

// Package latency defines the native eBPF latency histogram boundaries.
package latency

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// BucketCount includes the overflow bucket after the last finite bound.
const BucketCount = 24

// Point converts disjoint kernel counts and their nanosecond sum to a microsecond histogram.
func Point(buckets [BucketCount]uint64, sumNanoseconds uint64) metrix.HistogramPoint {
	// Metrix expects cumulative counts at finite bounds and derives the overflow
	// bucket from Count. The kernel increments just one bucket per completion.
	point := metrix.HistogramPoint{Sum: float64(sumNanoseconds) / 1000, Buckets: make([]metrix.BucketPoint, len(buckets)-1)}
	var count uint64
	for i := range point.Buckets {
		count += buckets[i]
		point.Buckets[i] = metrix.BucketPoint{UpperBound: float64(uint64(2) << i), CumulativeCount: float64(count)}
	}
	point.Count = float64(count + buckets[len(buckets)-1])
	return point
}
