// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// precision keeps the milliseconds of a time in seconds. The charts of these times divide by it.
const precision = 1000

// replicaDelayMetric is the asynchronous metric that is written with precision.
const replicaDelayMetric = "ReplicasMaxAbsoluteDelay"

func (m *collectorMetrics) write(s *snapshot) {
	m.writeEvents(s.events)

	for name, value := range s.metrics {
		m.metrics[name].Observe(value)
	}
	for name, value := range s.asyncMetrics {
		if name == replicaDelayMetric {
			value *= precision
		}
		m.asyncMetrics[name].Observe(value)
	}
	m.longestQuery.Observe(s.longestQuery * precision)

	m.writeTables(s.tables)
	m.writeDisks(s.disks)
}

func (m *collectorMetrics) writeEvents(events map[string]float64) {
	for name, counter := range m.events {
		// ClickHouse does not list an event that has not happened since it started, so a missing one is 0. An event
		// that the server version does not have looks the same.
		value := events[name]
		if failed, ok := failedEvents[name]; ok {
			value -= events[failed]
		}
		counter.ObserveTotal(value)
	}
}

func (m *collectorMetrics) writeTables(tables []tableSnapshot) {
	// A new map drops the gauges of the tables that are gone.
	current := make(map[tableID]tableGauges, len(tables))
	for _, table := range tables {
		gauges, ok := m.tables[table.id]
		if !ok {
			gauges = m.newTableGauges(table.id)
		}
		current[table.id] = gauges

		gauges.size.Observe(float64(table.bytes))
		gauges.parts.Observe(float64(table.parts))
		gauges.rows.Observe(float64(table.rows))
	}
	m.tables = current
}

func (m *collectorMetrics) writeDisks(disks []diskSnapshot) {
	for _, disk := range disks {
		labels := m.meter.LabelSet(metrix.Label{
			Key:   "disk_name",
			Value: disk.name,
		})
		m.diskFree.Observe(float64(disk.free), labels)
		m.diskUsed.Observe(float64(disk.total-disk.free), labels)
	}
}
