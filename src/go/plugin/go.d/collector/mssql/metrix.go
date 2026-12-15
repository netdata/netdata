// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// Pass label sets at observation time so the instruments do not retain departed entities.
type metrics struct {
	meter                           metrix.SnapshotMeter
	userConnections                 metrix.SnapshotGauge
	sessionConnectionsUser          metrix.SnapshotGauge
	sessionConnectionsInternal      metrix.SnapshotGauge
	blockedProcesses                metrix.SnapshotGauge
	batchRequests                   metrix.SnapshotCounter
	sqlCompilations                 metrix.SnapshotCounter
	sqlRecompilations               metrix.SnapshotCounter
	autoParamAttempts               metrix.SnapshotCounter
	autoParamSafe                   metrix.SnapshotCounter
	autoParamFailed                 metrix.SnapshotCounter
	sqlErrorsTotal                  metrix.SnapshotCounter
	bufferCacheHitRatio             metrix.SnapshotGauge
	bufferPageReads                 metrix.SnapshotCounter
	bufferPageWrites                metrix.SnapshotCounter
	bufferCheckpointPages           metrix.SnapshotCounter
	bufferPageLifeExpectancy        metrix.SnapshotGauge
	bufferLazyWrites                metrix.SnapshotCounter
	bufferPageLookups               metrix.SnapshotCounter
	pageSplits                      metrix.SnapshotCounter
	memoryTotal                     metrix.SnapshotGauge
	memoryConnection                metrix.SnapshotGauge
	memoryPendingGrants             metrix.SnapshotGauge
	memoryExternalBenefit           metrix.SnapshotGauge
	processMemoryResident           metrix.SnapshotGauge
	processMemoryVirtual            metrix.SnapshotGauge
	processMemoryUtilization        metrix.SnapshotGauge
	processPageFaults               metrix.SnapshotCounter
	osMemoryUsed                    metrix.SnapshotGauge
	osMemoryAvailable               metrix.SnapshotGauge
	osPagefileUsed                  metrix.SnapshotGauge
	osPagefileAvailable             metrix.SnapshotGauge
	databaseActiveTransactions      metrix.SnapshotGauge
	databaseTransactions            metrix.SnapshotCounter
	databaseWriteTransactions       metrix.SnapshotCounter
	databaseLogFlushes              metrix.SnapshotCounter
	databaseLogFlushed              metrix.SnapshotCounter
	databaseLogGrowths              metrix.SnapshotCounter
	databaseLogSizeUsed             metrix.SnapshotGauge
	databaseLogSizeFree             metrix.SnapshotGauge
	databaseLogPercentUsed          metrix.SnapshotGauge
	databaseLogTruncations          metrix.SnapshotCounter
	databaseLogShrinks              metrix.SnapshotCounter
	databaseDataFileSize            metrix.SnapshotGauge
	databaseBackupRestoreThroughput metrix.SnapshotCounter
	databaseState                   metrix.StateSetInstrument
	databaseAccessMode              metrix.StateSetInstrument
	databaseIOStallRead             metrix.SnapshotCounter
	databaseIOStallWrite            metrix.SnapshotCounter
	lockStatsDeadlocks              metrix.SnapshotCounter
	lockStatsWaits                  metrix.SnapshotCounter
	lockStatsTimeouts               metrix.SnapshotCounter
	lockStatsRequests               metrix.SnapshotCounter
	locksCount                      metrix.SnapshotGauge
	waitTotalMS                     metrix.SnapshotCounter
	waitResourceMS                  metrix.SnapshotCounter
	waitSignalMS                    metrix.SnapshotCounter
	waitTasks                       metrix.SnapshotCounter
	waitMaxMS                       metrix.SnapshotGauge
	replicationStatus               metrix.StateSetInstrument
	replicationWarningStatus        metrix.StateSetInstrument
	replicationLatencyAvg           metrix.SnapshotGauge
	replicationLatencyBest          metrix.SnapshotGauge
	replicationLatencyWorst         metrix.SnapshotGauge
	replicationSubscriptions        metrix.SnapshotGauge
	replicationAgentsRunning        metrix.SnapshotGauge
	agSyncHealthStatus              metrix.StateSetInstrument
	agRecoveryStatus                metrix.StateSetInstrument
	agReplicaRoleState              metrix.StateSetInstrument
	agReplicaConnectedState         metrix.StateSetInstrument
	agReplicaSyncHealthStatus       metrix.StateSetInstrument
	agDBSyncState                   metrix.StateSetInstrument
	agDBLogSendQueueSize            metrix.SnapshotGauge
	agDBLogSendRate                 metrix.SnapshotGauge
	agDBRedoQueueSize               metrix.SnapshotGauge
	agDBRedoRate                    metrix.SnapshotGauge
	agDBFilestreamSendRate          metrix.SnapshotGauge
	agDBSecondaryLagSeconds         metrix.SnapshotGauge
	agDBSuspensionStatus            metrix.StateSetInstrument
	agDBFailoverStatus              metrix.StateSetInstrument
	agDBJoinedState                 metrix.StateSetInstrument
	agClusterQuorumState            metrix.StateSetInstrument
	agClusterMemberState            metrix.StateSetInstrument
	agClusterMemberQuorumVotes      metrix.SnapshotGauge
	agPageRepairSuccessful          metrix.SnapshotGauge
	agPageRepairFailed              metrix.SnapshotGauge
	agCaptureThreads                metrix.SnapshotGauge
	agRedoThreads                   metrix.SnapshotGauge
	agParallelRedoThreads           metrix.SnapshotGauge
	job                             metrix.SnapshotMeasureSetGauge
	jobExecution                    metrix.SnapshotMeasureSetGauge
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	return metrics{
		meter:                           meter,
		userConnections:                 meter.Gauge("user_connections"),
		sessionConnectionsUser:          meter.Gauge("session_connections_user"),
		sessionConnectionsInternal:      meter.Gauge("session_connections_internal"),
		blockedProcesses:                meter.Gauge("blocked_processes"),
		batchRequests:                   meter.Counter("batch_requests"),
		sqlCompilations:                 meter.Counter("sql_compilations"),
		sqlRecompilations:               meter.Counter("sql_recompilations"),
		autoParamAttempts:               meter.Counter("auto_param_attempts"),
		autoParamSafe:                   meter.Counter("auto_param_safe"),
		autoParamFailed:                 meter.Counter("auto_param_failed"),
		sqlErrorsTotal:                  meter.Counter("sql_errors_total"),
		bufferCacheHitRatio:             meter.Gauge("buffer_cache_hit_ratio"),
		bufferPageReads:                 meter.Counter("buffer_page_reads"),
		bufferPageWrites:                meter.Counter("buffer_page_writes"),
		bufferCheckpointPages:           meter.Counter("buffer_checkpoint_pages"),
		bufferPageLifeExpectancy:        meter.Gauge("buffer_page_life_expectancy"),
		bufferLazyWrites:                meter.Counter("buffer_lazy_writes"),
		bufferPageLookups:               meter.Counter("buffer_page_lookups"),
		pageSplits:                      meter.Counter("page_splits"),
		memoryTotal:                     meter.Gauge("memory_total"),
		memoryConnection:                meter.Gauge("memory_connection"),
		memoryPendingGrants:             meter.Gauge("memory_pending_grants"),
		memoryExternalBenefit:           meter.Gauge("memory_external_benefit"),
		processMemoryResident:           meter.Gauge("process_memory_resident"),
		processMemoryVirtual:            meter.Gauge("process_memory_virtual"),
		processMemoryUtilization:        meter.Gauge("process_memory_utilization"),
		processPageFaults:               meter.Counter("process_page_faults"),
		osMemoryUsed:                    meter.Gauge("os_memory_used"),
		osMemoryAvailable:               meter.Gauge("os_memory_available"),
		osPagefileUsed:                  meter.Gauge("os_pagefile_used"),
		osPagefileAvailable:             meter.Gauge("os_pagefile_available"),
		databaseActiveTransactions:      meter.Gauge("database_active_transactions"),
		databaseTransactions:            meter.Counter("database_transactions"),
		databaseWriteTransactions:       meter.Counter("database_write_transactions"),
		databaseLogFlushes:              meter.Counter("database_log_flushes"),
		databaseLogFlushed:              meter.Counter("database_log_flushed"),
		databaseLogGrowths:              meter.Counter("database_log_growths"),
		databaseLogSizeUsed:             meter.Gauge("database_log_size_used"),
		databaseLogSizeFree:             meter.Gauge("database_log_size_free"),
		databaseLogPercentUsed:          meter.Gauge("database_log_percent_used"),
		databaseLogTruncations:          meter.Counter("database_log_truncations"),
		databaseLogShrinks:              meter.Counter("database_log_shrinks"),
		databaseDataFileSize:            meter.Gauge("database_data_file_size"),
		databaseBackupRestoreThroughput: meter.Counter("database_backup_restore_throughput"),
		databaseState: meter.StateSet(
			"database_state",
			metrix.WithStateSetStates(
				"online",
				"restoring",
				"recovering",
				"pending",
				"suspect",
				"emergency",
				"offline",
			),
		),
		databaseAccessMode: meter.StateSet(
			"database_access_mode",
			metrix.WithStateSetStates("read_only", "read_write"),
		),
		databaseIOStallRead:  meter.Counter("database_io_stall_read"),
		databaseIOStallWrite: meter.Counter("database_io_stall_write"),
		lockStatsDeadlocks:   meter.Counter("lock_stats_deadlocks"),
		lockStatsWaits:       meter.Counter("lock_stats_waits"),
		lockStatsTimeouts:    meter.Counter("lock_stats_timeouts"),
		lockStatsRequests:    meter.Counter("lock_stats_requests"),
		locksCount:           meter.Gauge("locks_count"),
		waitTotalMS:          meter.Counter("wait_total_ms"),
		waitResourceMS:       meter.Counter("wait_resource_ms"),
		waitSignalMS:         meter.Counter("wait_signal_ms"),
		waitTasks:            meter.Counter("wait_tasks"),
		waitMaxMS:            meter.Gauge("wait_max_ms"),
		replicationStatus: meter.StateSet(
			"replication_status",
			metrix.WithStateSetStates("started", "succeeded", "in_progress", "idle", "retrying", "failed"),
		),
		replicationWarningStatus: meter.StateSet(
			"replication_warning_status",
			metrix.WithStateSetStates(
				"expiration",
				"latency",
				"merge_expiration",
				"merge_slow_duration",
				"merge_fast_duration",
				"merge_fast_speed",
				"merge_slow_speed",
			),
		),
		replicationLatencyAvg:    meter.Gauge("replication_latency_avg"),
		replicationLatencyBest:   meter.Gauge("replication_latency_best"),
		replicationLatencyWorst:  meter.Gauge("replication_latency_worst"),
		replicationSubscriptions: meter.Gauge("replication_subscriptions"),
		replicationAgentsRunning: meter.Gauge("replication_agents_running"),
		agSyncHealthStatus: meter.StateSet(
			"ag_sync_health_status",
			metrix.WithStateSetStates("not_healthy", "partially_healthy", "healthy"),
		),
		agRecoveryStatus: meter.StateSet(
			"ag_recovery_status",
			metrix.WithStateSetStates(
				"primary_online",
				"primary_in_progress",
				"secondary_online",
				"secondary_in_progress",
			),
		),
		agReplicaRoleState: meter.StateSet(
			"ag_replica_role_state",
			metrix.WithStateSetStates("primary", "secondary", "resolving", "unknown"),
		),
		agReplicaConnectedState: meter.StateSet(
			"ag_replica_connected_state",
			metrix.WithStateSetStates("connected", "disconnected", "unknown"),
		),
		agReplicaSyncHealthStatus: meter.StateSet(
			"ag_replica_sync_health_status",
			metrix.WithStateSetStates("not_healthy", "partially_healthy", "healthy"),
		),
		agDBSyncState: meter.StateSet(
			"ag_db_sync_state",
			metrix.WithStateSetStates(
				"not_synchronizing",
				"synchronizing",
				"synchronized",
				"reverting",
				"initializing",
			),
		),
		agDBLogSendQueueSize:    meter.Gauge("ag_db_log_send_queue_size"),
		agDBLogSendRate:         meter.Gauge("ag_db_log_send_rate"),
		agDBRedoQueueSize:       meter.Gauge("ag_db_redo_queue_size"),
		agDBRedoRate:            meter.Gauge("ag_db_redo_rate"),
		agDBFilestreamSendRate:  meter.Gauge("ag_db_filestream_send_rate"),
		agDBSecondaryLagSeconds: meter.Gauge("ag_db_secondary_lag_seconds"),
		agDBSuspensionStatus: meter.StateSet(
			"ag_db_suspension_status",
			metrix.WithStateSetStates("active", "suspended"),
		),
		agDBFailoverStatus: meter.StateSet(
			"ag_db_failover_status",
			metrix.WithStateSetStates("ready", "not_ready"),
		),
		agDBJoinedState: meter.StateSet(
			"ag_db_joined_state",
			metrix.WithStateSetStates("joined", "not_joined"),
		),
		agClusterQuorumState: meter.StateSet(
			"ag_cluster_quorum_state",
			metrix.WithStateSetStates("normal", "forced", "unknown"),
		),
		agClusterMemberState: meter.StateSet(
			"ag_cluster_member_state",
			metrix.WithStateSetStates("up", "down"),
		),
		agClusterMemberQuorumVotes: meter.Gauge("ag_cluster_member_quorum_votes"),
		agPageRepairSuccessful:     meter.Gauge("ag_page_repair_successful"),
		agPageRepairFailed:         meter.Gauge("ag_page_repair_failed"),
		agCaptureThreads:           meter.Gauge("ag_capture_threads"),
		agRedoThreads:              meter.Gauge("ag_redo_threads"),
		agParallelRedoThreads:      meter.Gauge("ag_parallel_redo_threads"),
		job: meter.MeasureSetGauge("job", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{Name: "enabled"}, metrix.MeasureFieldSpec{Name: "disabled"},
		)),
		jobExecution: meter.MeasureSetGauge("job_execution", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{Name: "status_unknown"}, metrix.MeasureFieldSpec{Name: "status_ok"},
			metrix.MeasureFieldSpec{Name: "status_warning"}, metrix.MeasureFieldSpec{Name: "status_error"},
			metrix.MeasureFieldSpec{Name: "status_canceled"}, metrix.MeasureFieldSpec{Name: "duration"},
			metrix.MeasureFieldSpec{Name: "age"}, metrix.MeasureFieldSpec{Name: "current_time"},
		)),
	}
}

func (m *metrics) databaseLabels(name string) metrix.LabelSet {
	return m.meter.LabelSet(metrix.Label{Key: "database", Value: name})
}

func (m *metrics) replicaDatabaseLabels(group, replica, database string) metrix.LabelSet {
	return m.meter.LabelSet(
		metrix.Label{Key: "ag_name", Value: group},
		metrix.Label{Key: "replica_server", Value: replica},
		metrix.Label{Key: "database", Value: database},
	)
}

func (m *metrics) publicationLabels(database, publication string) metrix.LabelSet {
	return m.meter.LabelSet(
		metrix.Label{Key: "publisher_db", Value: database},
		metrix.Label{Key: "publication", Value: publication},
	)
}
