// SPDX-License-Identifier: GPL-3.0-or-later

package pika

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type serverMetrics struct {
	meter metrix.SnapshotMeter

	gauges   map[string]metrix.SnapshotGauge   // by INFO field
	counters map[string]metrix.SnapshotCounter // by INFO field

	// The metrics of a command or a database are created once, because creating them in every collection costs several
	// allocations each.
	commandCalls map[string]metrix.SnapshotCounter // by command
	keyCounts    map[keyCountsID]keyCountsMetrics
}

type keyCountsID struct {
	db       string
	dataType string
}

type keyCountsMetrics struct {
	keys    metrix.SnapshotGauge
	expires metrix.SnapshotGauge
	invalid metrix.SnapshotGauge
}

// newServerMetrics creates a metric for each charted INFO field, with the same name.
func newServerMetrics(store metrix.CollectorStore) *serverMetrics {
	meter := store.Write().SnapshotMeter("")

	m := &serverMetrics{
		meter:        meter,
		gauges:       make(map[string]metrix.SnapshotGauge, len(chartedGauges)),
		counters:     make(map[string]metrix.SnapshotCounter, len(chartedCounters)),
		commandCalls: make(map[string]metrix.SnapshotCounter),
		keyCounts:    make(map[keyCountsID]keyCountsMetrics),
	}
	for _, name := range chartedGauges {
		m.gauges[name] = meter.Gauge(name)
	}
	for _, name := range chartedCounters {
		m.counters[name] = meter.Counter(name)
	}
	return m
}

// observe skips the values that Pika did not report.
func (m *serverMetrics) observe(info *serverInfo) {
	for name, gauge := range m.gauges {
		if v, ok := info.fields[name]; ok {
			gauge.Observe(v)
		}
	}
	for name, counter := range m.counters {
		if v, ok := info.fields[name]; ok {
			counter.ObserveTotal(v)
		}
	}
	for _, cmd := range info.commands {
		m.commandCallsOf(cmd.command).ObserveTotal(cmd.calls)
	}
	for _, counts := range info.keys {
		metrics := m.keyCountsOf(counts.db, counts.dataType)
		metrics.keys.Observe(counts.keys)
		metrics.expires.Observe(counts.expires)
		metrics.invalid.Observe(counts.invalid)
	}
}

func (m *serverMetrics) commandCallsOf(command string) metrix.SnapshotCounter {
	if calls, ok := m.commandCalls[command]; ok {
		return calls
	}

	// The name is a part of the INFO reply. A copy lets the reply be freed.
	command = strings.Clone(command)
	calls := m.meter.WithLabels(metrix.Label{
		Key:   "command",
		Value: command,
	}).Counter("command_calls")
	m.commandCalls[command] = calls
	return calls
}

func (m *serverMetrics) keyCountsOf(db, dataType string) keyCountsMetrics {
	id := keyCountsID{
		db:       db,
		dataType: dataType,
	}
	if metrics, ok := m.keyCounts[id]; ok {
		return metrics
	}

	id.db = strings.Clone(db) // a part of the INFO reply too
	meter := m.meter.WithLabels(
		metrix.Label{
			Key:   "db",
			Value: id.db,
		},
		metrix.Label{
			Key:   "type",
			Value: id.dataType,
		},
	)
	metrics := keyCountsMetrics{
		keys:    meter.Gauge("database_keys"),
		expires: meter.Gauge("database_expires_keys"),
		invalid: meter.Gauge("database_invalid_keys"),
	}
	m.keyCounts[id] = metrics
	return metrics
}
