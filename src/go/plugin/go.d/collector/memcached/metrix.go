// SPDX-License-Identifier: GPL-3.0-or-later

package memcached

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics struct {
	gauges    map[string]metrix.SnapshotGauge
	counters  map[string]metrix.SnapshotCounter
	available metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	m := collectorMetrics{
		gauges:    make(map[string]metrix.SnapshotGauge),
		counters:  make(map[string]metrix.SnapshotCounter),
		available: meter.Gauge("avail"),
	}
	for _, key := range []string{"bytes", "curr_items", "curr_connections"} {
		m.gauges[key] = meter.Gauge(key)
	}
	for _, key := range []string{
		"bytes_read", "bytes_written", "rejected_connections", "total_connections",
		"total_items", "evictions", "reclaimed",
		"cmd_get", "cmd_set", "cmd_touch",
		"get_hits", "get_misses", "delete_hits", "delete_misses",
		"cas_hits", "cas_misses", "cas_badval",
		"incr_hits", "incr_misses", "decr_hits", "decr_misses",
		"touch_hits", "touch_misses",
	} {
		m.counters[key] = meter.Counter(key)
	}
	return m
}
