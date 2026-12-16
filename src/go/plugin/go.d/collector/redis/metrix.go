// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// gaugeFields and counterFields are the INFO fields charted as reported. They are also the metric names.
var (
	gaugeFields = []string{
		"connected_clients",
		"blocked_clients",
		"tracking_clients",
		"clients_in_timeout_table",
		"maxmemory",
		"used_memory",
		"used_memory_rss",
		"used_memory_peak",
		"used_memory_dataset",
		"used_memory_lua",
		"used_memory_scripts",
		"connected_slaves",
		"rdb_changes_since_last_save",
		"rdb_current_bgsave_time_sec",
		"uptime_in_seconds",
	}
	counterFields = []string{
		"total_connections_received",
		"rejected_connections",
		"total_commands_processed",
		"evicted_keys",
		"expired_keys",
		"total_net_input_bytes",
		"total_net_output_bytes",
	}
)

var masterLinkStates = []string{"up", "down"}

type collectorMetrics struct {
	meter metrix.SnapshotMeter

	gauges   map[string]metrix.SnapshotGauge   // by gaugeFields
	counters map[string]metrix.SnapshotCounter // by counterFields

	memFragmentationRatio metrix.SnapshotGauge
	keyspaceHitRate       metrix.SnapshotGauge

	pingMin metrix.SnapshotGauge
	pingMax metrix.SnapshotGauge
	pingAvg metrix.SnapshotGauge

	masterLinkStatus    metrix.StateSetInstrument
	masterLastIO        metrix.SnapshotGauge
	masterLinkDownSince metrix.SnapshotGauge

	rdbLastSaveAge    metrix.SnapshotGauge
	rdbLastSaveFailed metrix.SnapshotGauge
	aofCurrentSize    metrix.SnapshotGauge
	aofBaseSize       metrix.SnapshotGauge

	commands  map[string]commandMetrics
	databases map[string]databaseMetrics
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

func newCollectorMetrics(store metrix.CollectorStore) *collectorMetrics {
	meter := store.Write().SnapshotMeter("")

	gauges := make(map[string]metrix.SnapshotGauge, len(gaugeFields))
	for _, field := range gaugeFields {
		gauges[field] = meter.Gauge(field)
	}
	counters := make(map[string]metrix.SnapshotCounter, len(counterFields))
	for _, field := range counterFields {
		counters[field] = meter.Counter(field)
	}

	return &collectorMetrics{
		meter: meter,

		gauges:   gauges,
		counters: counters,

		memFragmentationRatio: meter.Gauge("mem_fragmentation_ratio"),
		keyspaceHitRate:       meter.Gauge("keyspace_hit_rate"),

		pingMin: meter.Gauge("ping_latency_min"),
		pingMax: meter.Gauge("ping_latency_max"),
		pingAvg: meter.Gauge("ping_latency_avg"),

		masterLinkStatus:    meter.StateSet("master_link_status", metrix.WithStateSetStates(masterLinkStates...)),
		masterLastIO:        meter.Gauge("master_last_io_seconds_ago"),
		masterLinkDownSince: meter.Gauge("master_link_down_since_seconds"),

		rdbLastSaveAge:    meter.Gauge("rdb_last_save_age_seconds"),
		rdbLastSaveFailed: meter.Gauge("rdb_last_save_failed"),
		aofCurrentSize:    meter.Gauge("aof_current_size"),
		aofBaseSize:       meter.Gauge("aof_base_size"),

		commands:  make(map[string]commandMetrics),
		databases: make(map[string]databaseMetrics),
	}
}

// command returns the metrics of a command. They are created once, because creating them in every collection costs
// several allocations per command.
func (mx *collectorMetrics) command(name string) commandMetrics {
	if cmd, ok := mx.commands[name]; ok {
		return cmd
	}

	// The name is a part of the INFO reply, and a name in upper case stays one after ToUpper. A copy lets the reply be
	// freed.
	name = strings.Clone(name)
	meter := mx.meter.WithLabels(metrix.Label{
		Key:   "command",
		Value: strings.ToUpper(name),
	})
	cmd := commandMetrics{
		calls:       meter.Counter("command_calls"),
		usec:        meter.Counter("command_usec"),
		usecPerCall: meter.Gauge("command_usec_per_call"),
	}
	mx.commands[name] = cmd
	return cmd
}

// database returns the metrics of a database, created once like those of a command.
func (mx *collectorMetrics) database(name string) databaseMetrics {
	if db, ok := mx.databases[name]; ok {
		return db
	}

	name = strings.Clone(name)
	meter := mx.meter.WithLabels(metrix.Label{
		Key:   "db",
		Value: name,
	})
	db := databaseMetrics{
		keys:    meter.Gauge("database_keys"),
		expires: meter.Gauge("database_expires_keys"),
	}
	mx.databases[name] = db
	return db
}
