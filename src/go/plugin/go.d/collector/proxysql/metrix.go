// SPDX-License-Identifier: GPL-3.0-or-later

package proxysql

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

var backendStatuses = [...]string{"online", "shunned", "offline_soft", "offline_hard"}

// Each stats_mysql_commands_counters row contains two totals and disjoint execution time ranges.
var commandColumns = [...]string{
	"Total_cnt", "Total_Time_us",
	"cnt_100us", "cnt_500us", "cnt_1ms", "cnt_5ms", "cnt_10ms", "cnt_50ms",
	"cnt_100ms", "cnt_500ms", "cnt_1s", "cnt_5s", "cnt_10s", "cnt_INFs",
}

type metrics struct {
	meter    metrix.SnapshotMeter
	gauges   map[string]metrix.SnapshotGauge
	counters map[string]metrix.SnapshotCounter
	commands metrix.SnapshotMeasureSetCounterVec

	userConnections   metrix.SnapshotGauge
	userUtilization   metrix.SnapshotGauge
	hostgroupBackends metrix.SnapshotMeasureSetGauge
	backendStatus     metrix.StateSetInstrument
	backendFree       metrix.SnapshotGauge
	backendUsed       metrix.SnapshotGauge
	backendOK         metrix.SnapshotCounter
	backendErr        metrix.SnapshotCounter
	backendQueries    metrix.SnapshotCounter
	backendSent       metrix.SnapshotCounter
	backendRecv       metrix.SnapshotCounter
	backendLatency    metrix.SnapshotGauge
}

func newMetrics(store metrix.CollectorStore) *metrics {
	meter := store.Write().SnapshotMeter("")
	// The command vocabulary is fixed by ProxySQL. Other entities can churn and use direct label sets.
	commands := meter.Vec("command")
	commandFields := make([]metrix.MeasureFieldSpec, len(commandColumns))
	for i, column := range commandColumns {
		commandFields[i].Name = strings.ToLower(column)
	}
	statusFields := make([]metrix.MeasureFieldSpec, len(backendStatuses))
	for i, name := range backendStatuses {
		statusFields[i].Name = name
	}
	m := &metrics{
		meter:             meter,
		gauges:            make(map[string]metrix.SnapshotGauge),
		counters:          make(map[string]metrix.SnapshotCounter),
		commands:          commands.MeasureSetCounter("mysql_command", metrix.WithMeasureSetFields(commandFields...)),
		userConnections:   meter.Gauge("mysql_user_frontend_connections"),
		userUtilization:   meter.Gauge("mysql_user_frontend_connections_utilization"),
		hostgroupBackends: meter.MeasureSetGauge("hostgroup_backends", metrix.WithMeasureSetFields(statusFields...)),
		// An unrecognized backend status leaves all four known states inactive.
		backendStatus: meter.StateSet("backend_status", metrix.WithStateSetMode(metrix.ModeBitSet),
			metrix.WithStateSetStates(backendStatuses[:]...)),
		backendFree:    meter.Gauge("backend_connections_free"),
		backendUsed:    meter.Gauge("backend_connections_used"),
		backendOK:      meter.Counter("backend_connections_ok"),
		backendErr:     meter.Counter("backend_connections_err"),
		backendQueries: meter.Counter("backend_queries"),
		backendSent:    meter.Counter("backend_bytes_sent"),
		backendRecv:    meter.Counter("backend_bytes_recv"),
		backendLatency: meter.Gauge("backend_latency_us"),
	}
	// Bind only the charted rows of stats_mysql_global and stats_memory_metrics.
	for _, name := range []string{
		"Client_Connections_connected", "Client_Connections_non_idle",
		"Client_Connections_hostgroup_locked", "Server_Connections_connected",
		"Active_Transactions", "Stmt_Server_Active_Total",
		"Stmt_Server_Active_Unique", "Stmt_Client_Active_Total",
		"Stmt_Client_Active_Unique", "Stmt_Cached",
		"Query_Cache_Entries", "Query_Cache_Memory_bytes",
		"MySQL_Monitor_Workers", "MySQL_Monitor_Workers_Aux",
		"jemalloc_active", "jemalloc_allocated",
		"jemalloc_mapped", "jemalloc_metadata",
		"jemalloc_resident", "jemalloc_retained",
		"Auth_memory", "SQLite3_memory_bytes",
		"query_digest_memory", "mysql_query_rules_memory",
		"mysql_firewall_users_table", "mysql_firewall_users_config",
		"mysql_firewall_rules_table", "mysql_firewall_rules_config",
		"stack_memory_mysql_threads", "stack_memory_admin_threads",
		"stack_memory_cluster_threads", "ProxySQL_Uptime",
	} {
		m.gauges[name] = meter.Gauge(strings.ToLower(name))
	}
	for _, name := range []string{
		"Client_Connections_created", "Client_Connections_aborted",
		"Server_Connections_created", "Server_Connections_aborted",
		"Server_Connections_delayed", "Queries_backends_bytes_recv",
		"Queries_backends_bytes_sent", "Queries_frontends_bytes_recv",
		"Queries_frontends_bytes_sent", "Questions",
		"Slow_queries", "Com_autocommit",
		"Com_autocommit_filtered", "Com_commit",
		"Com_commit_filtered", "Com_rollback",
		"Com_rollback_filtered", "Com_backend_change_user",
		"Com_backend_init_db", "Com_backend_set_names",
		"Com_frontend_init_db", "Com_frontend_set_names",
		"Com_frontend_use_db", "Com_backend_stmt_prepare",
		"Com_backend_stmt_execute", "Com_backend_stmt_close",
		"Com_frontend_stmt_prepare", "Com_frontend_stmt_execute",
		"Com_frontend_stmt_close", "Query_Cache_bytes_IN",
		"Query_Cache_bytes_OUT", "Query_Cache_count_GET",
		"Query_Cache_count_SET", "Query_Cache_count_GET_OK",
		"MySQL_Monitor_Workers_Started", "MySQL_Monitor_connect_check_OK",
		"MySQL_Monitor_connect_check_ERR", "MySQL_Monitor_ping_check_OK",
		"MySQL_Monitor_ping_check_ERR", "MySQL_Monitor_read_only_check_OK",
		"MySQL_Monitor_read_only_check_ERR", "MySQL_Monitor_replication_lag_check_OK",
		"MySQL_Monitor_replication_lag_check_ERR",
	} {
		m.counters[name] = meter.Counter(strings.ToLower(name))
	}
	return m
}
