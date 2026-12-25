// SPDX-License-Identifier: GPL-3.0-or-later

package pika

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type collectorMetrics struct {
	meter metrix.SnapshotMeter

	connections metrix.SnapshotCounter
	clients     metrix.SnapshotGauge
	memory      metrix.SnapshotGauge
	replicas    metrix.SnapshotGauge
	commands    metrix.SnapshotCounter
	uptime      metrix.SnapshotGauge

	calls    map[string]metrix.SnapshotCounter
	keyspace map[keyspaceID]keyspaceMetrics
}

type keyspaceID struct {
	db       string
	dataType string
}

type keyspaceMetrics struct {
	keys    metrix.SnapshotGauge
	expires metrix.SnapshotGauge
	invalid metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) *collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return &collectorMetrics{
		meter:       meter,
		connections: meter.Counter("total_connections_received"),
		clients:     meter.Gauge("connected_clients"),
		memory:      meter.Gauge("used_memory"),
		replicas:    meter.Gauge("connected_slaves"),
		commands:    meter.Counter("total_commands_processed"),
		uptime:      meter.Gauge("uptime_in_seconds"),
		calls:       make(map[string]metrix.SnapshotCounter),
		keyspace:    make(map[keyspaceID]keyspaceMetrics),
	}
}

// Command names and configured databases recur across polls. Bind each handle
// once and copy the label text so it does not retain the entire INFO reply.
func (m *collectorMetrics) commandCalls(name string) metrix.SnapshotCounter {
	if calls, ok := m.calls[name]; ok {
		return calls
	}
	name = strings.Clone(name)
	calls := m.meter.WithLabels(metrix.Label{
		Key:   "command",
		Value: name,
	}).Counter("command_calls")
	m.calls[name] = calls
	return calls
}

func (m *collectorMetrics) database(id keyspaceID) keyspaceMetrics {
	if metrics, ok := m.keyspace[id]; ok {
		return metrics
	}
	id.db = strings.Clone(id.db)
	id.dataType = strings.Clone(id.dataType)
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
	metrics := keyspaceMetrics{
		keys:    meter.Gauge("database_keys"),
		expires: meter.Gauge("database_expires_keys"),
		invalid: meter.Gauge("database_invalid_keys"),
	}
	m.keyspace[id] = metrics
	return metrics
}

func (m *collectorMetrics) writeField(name string, value float64) {
	switch name {
	case "total_connections_received":
		m.connections.ObserveTotal(value)
	case "connected_clients":
		m.clients.Observe(value)
	case "used_memory":
		m.memory.Observe(value)
	case "connected_slaves":
		m.replicas.Observe(value)
	case "total_commands_processed":
		m.commands.ObserveTotal(value)
	case "uptime_in_seconds":
		m.uptime.Observe(value)
	}
}
