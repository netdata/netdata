// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type collectorMetrics struct {
	// Numeric fields that map directly from INFO to a chart dimension.
	gauges   map[string]metrix.SnapshotGauge
	counters map[string]metrix.SnapshotCounter

	hitRate             metrix.SnapshotGauge
	lastSaveAge         metrix.SnapshotGauge
	lastSaveStatus      metrix.SnapshotGauge
	lastIO              metrix.SnapshotGauge
	masterLinkStatus    metrix.StateSetInstrument
	masterLinkDownSince metrix.SnapshotGauge
	aofCurrentSize      metrix.SnapshotGauge
	aofBaseSize         metrix.SnapshotGauge

	meter     metrix.SnapshotMeter
	commands  map[string]commandMetrics
	databases map[string]databaseMetrics

	pingMin metrix.SnapshotGauge
	pingMax metrix.SnapshotGauge
	pingAvg metrix.SnapshotGauge
}

var masterLinkStates = []string{"up", "down"}

func newCollectorMetrics(store metrix.CollectorStore) *collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	mx := &collectorMetrics{
		gauges:              make(map[string]metrix.SnapshotGauge),
		counters:            make(map[string]metrix.SnapshotCounter),
		hitRate:             meter.Gauge("keyspace_hit_rate"),
		lastSaveAge:         meter.Gauge("rdb_last_save_time"),
		lastSaveStatus:      meter.Gauge("rdb_last_bgsave_status"),
		lastIO:              meter.Gauge("master_last_io_seconds_ago"),
		masterLinkStatus:    meter.StateSet("master_link_status", metrix.WithStateSetStates(masterLinkStates...)),
		masterLinkDownSince: meter.Gauge("master_link_down_since_seconds"),
		aofCurrentSize:      meter.Gauge("aof_current_size"),
		aofBaseSize:         meter.Gauge("aof_base_size"),
		meter:               meter,
		commands:            make(map[string]commandMetrics),
		databases:           make(map[string]databaseMetrics),
		pingMin:             meter.Gauge("ping_latency_min"),
		pingMax:             meter.Gauge("ping_latency_max"),
		pingAvg:             meter.Gauge("ping_latency_avg"),
	}
	for _, name := range []string{
		"connected_clients", "blocked_clients", "tracking_clients", "clients_in_timeout_table",
		"maxmemory", "used_memory", "used_memory_rss", "used_memory_peak", "used_memory_dataset",
		"used_memory_lua", "used_memory_scripts", "mem_fragmentation_ratio",
		"connected_slaves", "rdb_changes_since_last_save",
		"rdb_current_bgsave_time_sec", "uptime_in_seconds",
	} {
		mx.gauges[name] = meter.Gauge(name)
	}
	for _, name := range []string{
		"total_connections_received", "rejected_connections", "total_commands_processed",
		"evicted_keys", "total_net_input_bytes", "total_net_output_bytes", "expired_keys",
	} {
		mx.counters[name] = meter.Counter(name)
	}
	return mx
}

type commandMetrics struct {
	calls       metrix.SnapshotCounter
	usec        metrix.SnapshotCounter
	usecPerCall metrix.SnapshotGauge
}

type databaseMetrics struct {
	keys    metrix.SnapshotGauge
	expires metrix.SnapshotGauge
}

// Bind each command's instruments together. The server command table and
// configured databases supply the dimension identities, never user keys.
func (mx *collectorMetrics) command(name string) commandMetrics {
	if handles, ok := mx.commands[name]; ok {
		return handles
	}
	// The field name is a substring of the entire INFO reply.
	name = strings.Clone(name)
	meter := mx.meter.WithLabels(metrix.Label{Key: "command", Value: strings.ToUpper(name)})
	handles := commandMetrics{
		calls:       meter.Counter("command_calls"),
		usec:        meter.Counter("command_usec"),
		usecPerCall: meter.Gauge("command_usec_per_call"),
	}
	mx.commands[name] = handles
	return handles
}

func (mx *collectorMetrics) database(name string) databaseMetrics {
	if handles, ok := mx.databases[name]; ok {
		return handles
	}
	name = strings.Clone(name)
	meter := mx.meter.WithLabels(metrix.Label{Key: "db", Value: name})
	handles := databaseMetrics{
		keys:    meter.Gauge("database_keys"),
		expires: meter.Gauge("database_expires_keys"),
	}
	mx.databases[name] = handles
	return handles
}
