// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics struct {
	meter              metrix.SnapshotMeter
	events             map[string]eventMetric
	gauges             map[string]metrix.SnapshotGauge
	asyncMetrics       map[string]metrix.SnapshotGauge
	longestQuery       metrix.SnapshotGauge
	diskFree, diskUsed metrix.SnapshotGauge
	tables             map[tableID]tableMetrics
}

type eventMetric struct {
	index   int
	counter metrix.SnapshotCounter
}

func newCollectorMetrics(store metrix.CollectorStore) *collectorMetrics {
	m := store.Write().SnapshotMeter("")
	mx := &collectorMetrics{
		meter:  m,
		events: make(map[string]eventMetric, len(systemEvents)),
		gauges: make(map[string]metrix.SnapshotGauge, len(systemMetrics)),
		asyncMetrics: map[string]metrix.SnapshotGauge{
			"Uptime":                   m.Gauge("async_metrics_Uptime"),
			"MaxPartCountForPartition": m.Gauge("async_metrics_MaxPartCountForPartition"),
			"ReplicasMaxAbsoluteDelay": m.Gauge("async_metrics_ReplicasMaxAbsoluteDelay"),
		},
		longestQuery: m.Gauge("LongestRunningQueryTime"),
		diskFree:     m.Gauge("disk_free_space_bytes"),
		diskUsed:     m.Gauge("disk_used_space_bytes"),
	}
	// These three totals include failures. The collection path subtracts them before observation.
	for i, name := range systemEvents {
		metric := name
		switch name {
		case "Query", "SelectQuery", "InsertQuery":
			metric = "Successful" + name
		}
		mx.events[name] = eventMetric{index: i, counter: m.Counter("events_" + metric)}
	}
	for _, name := range systemMetrics {
		mx.gauges[name] = m.Gauge("metrics_" + name)
	}
	return mx
}

type tableID struct {
	database string
	table    string
}

type tableMetrics struct {
	size  metrix.SnapshotGauge
	parts metrix.SnapshotGauge
	rows  metrix.SnapshotGauge
}

func (mx *collectorMetrics) table(id tableID) tableMetrics {
	if t, ok := mx.tables[id]; ok {
		return t
	}
	meter := mx.meter.WithLabels(
		metrix.Label{Key: "database", Value: id.database},
		metrix.Label{Key: "table", Value: id.table},
	)
	return tableMetrics{
		size:  meter.Gauge("table_size_bytes"),
		parts: meter.Gauge("table_parts"),
		rows:  meter.Gauge("table_rows"),
	}
}
