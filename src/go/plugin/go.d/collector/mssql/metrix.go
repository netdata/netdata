// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"math"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/waitcategory"
)

// metrics groups the instruments by the part of SQL Server they describe. Labels are passed
// with each observation, so the instruments keep no state for databases, jobs or replicas
// that are gone.
type metrics struct {
	meter metrix.SnapshotMeter

	instance    instanceMetrics
	database    databaseMetrics
	lock        lockMetrics
	wait        waitMetrics
	job         jobMetrics
	replication replicationMetrics
	ag          agMetrics
}

// A failed optional read should leave a gap in an existing chart, without
// creating charts for sources the login has never been able to read.
type optionalGauges struct {
	gauge metrix.SnapshotMeasureSetGauge
	empty metrix.MeasureSetPoint
	seen  bool
}

func newOptionalGauges(meter metrix.SnapshotMeter, name string, fields ...metrix.MeasureFieldSpec) optionalGauges {
	empty := make([]float64, len(fields))
	for i := range empty {
		empty[i] = math.NaN()
	}
	return optionalGauges{
		gauge: meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(fields...)),
		empty: metrix.MeasureSetPoint{
			Values: empty,
		},
	}
}

func (m *optionalGauges) observe(values ...float64) {
	m.gauge.ObservePoint(metrix.MeasureSetPoint{
		Values: values,
	})
	m.seen = true
}

func (m *optionalGauges) gap() {
	if m.seen {
		m.gauge.ObservePoint(m.empty)
	}
}

type instanceMetrics struct {
	userConnections      metrix.SnapshotGauge
	userSessions         metrix.SnapshotGauge
	internalSessions     metrix.SnapshotGauge
	blockedProcesses     metrix.SnapshotGauge
	longestBlockDuration metrix.SnapshotGauge
	oldestTransactionAge metrix.SnapshotGauge
	batchRequests        metrix.SnapshotCounter
	compilations         metrix.SnapshotCounter
	recompilations       metrix.SnapshotCounter
	autoParamAttempts    metrix.SnapshotCounter
	autoParamSafe        metrix.SnapshotCounter
	autoParamFailed      metrix.SnapshotCounter
	sqlErrors            metrix.SnapshotCounter
	pageSplits           metrix.SnapshotCounter
	osMemoryUsed         metrix.SnapshotGauge
	osMemoryAvailable    metrix.SnapshotGauge
	osPagefileUsed       metrix.SnapshotGauge
	osPagefileAvailable  metrix.SnapshotGauge

	activeSessions optionalGauges
	cpuUser        metrix.SnapshotCounter
	cpuSystem      metrix.SnapshotCounter
	tasksWaiting   optionalGauges
	workers        optionalGauges
	tempdbSpace    optionalGauges

	bufferCacheHitRatio      metrix.SnapshotGauge
	bufferPageLifeExpectancy metrix.SnapshotGauge
	bufferPageReads          metrix.SnapshotCounter
	bufferPageWrites         metrix.SnapshotCounter
	bufferPageLookups        metrix.SnapshotCounter
	bufferCheckpointPages    metrix.SnapshotCounter
	bufferLazyWrites         metrix.SnapshotCounter

	memoryTotal           metrix.SnapshotGauge
	memoryConnection      metrix.SnapshotGauge
	memoryPendingGrants   metrix.SnapshotGauge
	memoryExternalBenefit metrix.SnapshotGauge

	processMemoryResident    metrix.SnapshotGauge
	processMemoryVirtual     metrix.SnapshotGauge
	processMemoryUtilization metrix.SnapshotGauge
	processPageFaults        metrix.SnapshotCounter
}

type databaseMetrics struct {
	state                   metrix.StateSetInstrument
	accessMode              metrix.StateSetInstrument
	activeTransactions      metrix.SnapshotGauge
	transactions            metrix.SnapshotCounter
	writeTransactions       metrix.SnapshotCounter
	backupRestoreThroughput metrix.SnapshotCounter
	dataFileSize            metrix.SnapshotGauge
	ioStallRead             metrix.SnapshotCounter
	ioStallWrite            metrix.SnapshotCounter

	ioOperations metrix.SnapshotMeasureSetGauge
	ioLatency    metrix.SnapshotMeasureSetGauge

	withoutBackup struct {
		full              metrix.SnapshotMeasureSetGauge
		differential, log metrix.SnapshotGauge
	}

	logFlushes     metrix.SnapshotCounter
	logFlushed     metrix.SnapshotCounter
	logGrowths     metrix.SnapshotCounter
	logTruncations metrix.SnapshotCounter
	logShrinks     metrix.SnapshotCounter
	logSizeUsed    metrix.SnapshotGauge
	logSizeFree    metrix.SnapshotGauge
	logPercentUsed metrix.SnapshotGauge
}

type lockMetrics struct {
	deadlocks metrix.SnapshotCounter
	waits     metrix.SnapshotCounter
	timeouts  metrix.SnapshotCounter
	requests  metrix.SnapshotCounter
	current   metrix.SnapshotGauge
}

type waitMetrics struct {
	totalTime    metrix.SnapshotCounter
	resourceTime metrix.SnapshotCounter
	signalTime   metrix.SnapshotCounter
	maxTime      metrix.SnapshotGauge
	tasks        metrix.SnapshotCounter
}

// jobMetrics are measure sets because a job whose data is unavailable reports NaN: a gap
// that keeps its charts.
type jobMetrics struct {
	status    metrix.SnapshotMeasureSetGauge
	execution metrix.SnapshotMeasureSetGauge
}

type replicationMetrics struct {
	status        metrix.StateSetInstrument
	warnings      metrix.StateSetInstrument
	latencyAvg    metrix.SnapshotGauge
	latencyBest   metrix.SnapshotGauge
	latencyWorst  metrix.SnapshotGauge
	subscriptions metrix.SnapshotGauge
	agentsRunning metrix.SnapshotGauge
}

type agMetrics struct {
	syncHealth          metrix.StateSetInstrument
	recovery            metrix.StateSetInstrument
	captureThreads      metrix.SnapshotGauge
	redoThreads         metrix.SnapshotGauge
	parallelRedoThreads metrix.SnapshotGauge

	replicaRole       metrix.StateSetInstrument
	replicaConnected  metrix.StateSetInstrument
	replicaSyncHealth metrix.StateSetInstrument

	databaseSync               metrix.StateSetInstrument
	databaseSuspension         metrix.StateSetInstrument
	databaseFailover           metrix.StateSetInstrument
	databaseJoined             metrix.StateSetInstrument
	databaseLogSendQueue       metrix.SnapshotGauge
	databaseLogSendRate        metrix.SnapshotGauge
	databaseRedoQueue          metrix.SnapshotGauge
	databaseRedoRate           metrix.SnapshotGauge
	databaseFilestreamSendRate metrix.SnapshotGauge
	databaseSecondaryLag       metrix.SnapshotGauge

	clusterQuorum      metrix.StateSetInstrument
	clusterMember      metrix.StateSetInstrument
	clusterMemberVotes metrix.SnapshotGauge

	pageRepairSuccessful metrix.SnapshotGauge
	pageRepairFailed     metrix.SnapshotGauge
}

func newMetrics(store metrix.CollectorStore) *metrics {
	meter := store.Write().SnapshotMeter("")
	return &metrics{
		meter:       meter,
		instance:    newInstanceMetrics(meter),
		database:    newDatabaseMetrics(meter),
		lock:        newLockMetrics(meter),
		wait:        newWaitMetrics(meter),
		job:         newJobMetrics(meter),
		replication: newReplicationMetrics(meter),
		ag:          newAGMetrics(meter),
	}
}

func newInstanceMetrics(meter metrix.SnapshotMeter) instanceMetrics {
	var activeSessions [activityNone]metrix.MeasureFieldSpec
	for i, name := range activityNames {
		activeSessions[i] = metrix.MeasureFieldSpec{
			Name: name,
		}
	}
	return instanceMetrics{
		userConnections:      meter.Gauge("user_connections"),
		userSessions:         meter.Gauge("session_connections_user"),
		internalSessions:     meter.Gauge("session_connections_internal"),
		blockedProcesses:     meter.Gauge("blocked_processes"),
		longestBlockDuration: meter.Gauge("longest_block_duration", metrix.WithFloat(true)),
		oldestTransactionAge: meter.Gauge("oldest_transaction_age"),
		batchRequests:        meter.Counter("batch_requests"),
		compilations:         meter.Counter("sql_compilations"),
		recompilations:       meter.Counter("sql_recompilations"),
		autoParamAttempts:    meter.Counter("auto_param_attempts"),
		autoParamSafe:        meter.Counter("auto_param_safe"),
		autoParamFailed:      meter.Counter("auto_param_failed"),
		sqlErrors:            meter.Counter("sql_errors_total"),
		pageSplits:           meter.Counter("page_splits"),
		osMemoryUsed:         meter.Gauge("os_memory_used"),
		osMemoryAvailable:    meter.Gauge("os_memory_available"),
		osPagefileUsed:       meter.Gauge("os_pagefile_used"),
		osPagefileAvailable:  meter.Gauge("os_pagefile_available"),

		activeSessions: newOptionalGauges(meter, "active_sessions", activeSessions[:]...),
		cpuUser:        meter.Counter("cpu_user_ms"),
		cpuSystem:      meter.Counter("cpu_system_ms"),
		tasksWaiting: newOptionalGauges(meter, "tasks_waiting",
			metrix.MeasureFieldSpec{
				Name: "cpu",
			},
			metrix.MeasureFieldSpec{
				Name: "worker_thread",
			}),
		workers: newOptionalGauges(meter, "worker_threads",
			metrix.MeasureFieldSpec{
				Name: "active",
			},
			metrix.MeasureFieldSpec{
				Name: "limit",
			},
			metrix.MeasureFieldSpec{
				Name:  "utilization",
				Float: true,
			}),
		tempdbSpace: newOptionalGauges(meter, "tempdb_space",
			metrix.MeasureFieldSpec{
				Name: "user_objects",
			},
			metrix.MeasureFieldSpec{
				Name: "internal_objects",
			},
			metrix.MeasureFieldSpec{
				Name: "version_store",
			},
			metrix.MeasureFieldSpec{
				Name: "other",
			},
			metrix.MeasureFieldSpec{
				Name: "free",
			}),

		bufferCacheHitRatio:      meter.Gauge("buffer_cache_hit_ratio"),
		bufferPageLifeExpectancy: meter.Gauge("buffer_page_life_expectancy"),
		bufferPageReads:          meter.Counter("buffer_page_reads"),
		bufferPageWrites:         meter.Counter("buffer_page_writes"),
		bufferPageLookups:        meter.Counter("buffer_page_lookups"),
		bufferCheckpointPages:    meter.Counter("buffer_checkpoint_pages"),
		bufferLazyWrites:         meter.Counter("buffer_lazy_writes"),

		memoryTotal:           meter.Gauge("memory_total"),
		memoryConnection:      meter.Gauge("memory_connection"),
		memoryPendingGrants:   meter.Gauge("memory_pending_grants"),
		memoryExternalBenefit: meter.Gauge("memory_external_benefit"),

		processMemoryResident:    meter.Gauge("process_memory_resident"),
		processMemoryVirtual:     meter.Gauge("process_memory_virtual"),
		processMemoryUtilization: meter.Gauge("process_memory_utilization"),
		processPageFaults:        meter.Counter("process_page_faults"),
	}
}

func newDatabaseMetrics(meter metrix.SnapshotMeter) databaseMetrics {
	m := databaseMetrics{
		state:                   newStateSet(meter, "database_state", databaseStates.names()...),
		accessMode:              newStateSet(meter, "database_access_mode", "read_only", "read_write"),
		activeTransactions:      meter.Gauge("database_active_transactions"),
		transactions:            meter.Counter("database_transactions"),
		writeTransactions:       meter.Counter("database_write_transactions"),
		backupRestoreThroughput: meter.Counter("database_backup_restore_throughput"),
		dataFileSize:            meter.Gauge("database_data_file_size"),
		ioStallRead:             meter.Counter("database_io_stall_read"),
		ioStallWrite:            meter.Counter("database_io_stall_write"),

		logFlushes:     meter.Counter("database_log_flushes"),
		logFlushed:     meter.Counter("database_log_flushed"),
		logGrowths:     meter.Counter("database_log_growths"),
		logTruncations: meter.Counter("database_log_truncations"),
		logShrinks:     meter.Counter("database_log_shrinks"),
		logSizeUsed:    meter.Gauge("database_log_size_used"),
		logSizeFree:    meter.Gauge("database_log_size_free"),
		logPercentUsed: meter.Gauge("database_log_percent_used"),
	}

	fields := metrix.WithMeasureSetFields(
		metrix.MeasureFieldSpec{
			Name:  "data_read",
			Float: true,
		},
		metrix.MeasureFieldSpec{
			Name:  "data_write",
			Float: true,
		},
		metrix.MeasureFieldSpec{
			Name:  "log_read",
			Float: true,
		},
		metrix.MeasureFieldSpec{
			Name:  "log_write",
			Float: true,
		},
	)
	m.ioOperations = meter.MeasureSetGauge("database_io_operations", fields)
	m.ioLatency = meter.MeasureSetGauge("database_io_latency", fields)
	// Only full is always present. An empty full value updates the chart without
	// introducing log or differential dimensions on databases that never had them.
	m.withoutBackup.full = meter.MeasureSetGauge("database_time_without_backup",
		metrix.WithMeasureSetFields(metrix.MeasureFieldSpec{
			Name: "full",
		}))
	m.withoutBackup.differential = meter.Gauge("database_time_without_backup_differential")
	m.withoutBackup.log = meter.Gauge("database_time_without_backup_log")
	return m
}

func newLockMetrics(meter metrix.SnapshotMeter) lockMetrics {
	return lockMetrics{
		deadlocks: meter.Counter("lock_stats_deadlocks"),
		waits:     meter.Counter("lock_stats_waits"),
		timeouts:  meter.Counter("lock_stats_timeouts"),
		requests:  meter.Counter("lock_stats_requests"),
		current:   meter.Gauge("locks_count"),
	}
}

func newWaitMetrics(meter metrix.SnapshotMeter) waitMetrics {
	return waitMetrics{
		totalTime:    meter.Counter("wait_total_ms"),
		resourceTime: meter.Counter("wait_resource_ms"),
		signalTime:   meter.Counter("wait_signal_ms"),
		maxTime:      meter.Gauge("wait_max_ms"),
		tasks:        meter.Counter("wait_tasks"),
	}
}

func newJobMetrics(meter metrix.SnapshotMeter) jobMetrics {
	execution := []metrix.MeasureFieldSpec{{Name: "duration"}, {Name: "age"}, {Name: "current_time"}}
	for _, status := range jobExecutionStatuses {
		execution = append(execution, metrix.MeasureFieldSpec{
			Name: jobExecutionStatusField(status),
		})
	}
	return jobMetrics{
		status: meter.MeasureSetGauge("job", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "enabled",
			},
			metrix.MeasureFieldSpec{
				Name: "disabled",
			},
		)),
		execution: meter.MeasureSetGauge("job_execution", metrix.WithMeasureSetFields(execution...)),
	}
}

func newReplicationMetrics(meter metrix.SnapshotMeter) replicationMetrics {
	return replicationMetrics{
		status:        newStateSet(meter, "replication_status", replicationStates.names()...),
		warnings:      newStateSet(meter, "replication_warning_status", replicationWarnings...),
		latencyAvg:    meter.Gauge("replication_latency_avg"),
		latencyBest:   meter.Gauge("replication_latency_best"),
		latencyWorst:  meter.Gauge("replication_latency_worst"),
		subscriptions: meter.Gauge("replication_subscriptions"),
		agentsRunning: meter.Gauge("replication_agents_running"),
	}
}

func newAGMetrics(meter metrix.SnapshotMeter) agMetrics {
	return agMetrics{
		syncHealth: newStateSet(meter, "ag_sync_health_status", agSyncHealthStates.names()...),
		recovery: newStateSet(meter, "ag_recovery_status",
			"primary_online", "primary_in_progress", "secondary_online", "secondary_in_progress"),
		captureThreads:      meter.Gauge("ag_capture_threads"),
		redoThreads:         meter.Gauge("ag_redo_threads"),
		parallelRedoThreads: meter.Gauge("ag_parallel_redo_threads"),

		replicaRole:       newStateSet(meter, "ag_replica_role_state", agReplicaRoles.names()...),
		replicaConnected:  newStateSet(meter, "ag_replica_connected_state", agReplicaConnStates.names()...),
		replicaSyncHealth: newStateSet(meter, "ag_replica_sync_health_status", agSyncHealthStates.names()...),

		databaseSync:               newStateSet(meter, "ag_db_sync_state", agDatabaseSyncStates.names()...),
		databaseSuspension:         newStateSet(meter, "ag_db_suspension_status", agSuspensionStates.names()...),
		databaseFailover:           newStateSet(meter, "ag_db_failover_status", agFailoverStates.names()...),
		databaseJoined:             newStateSet(meter, "ag_db_joined_state", agJoinedStates.names()...),
		databaseLogSendQueue:       meter.Gauge("ag_db_log_send_queue_size"),
		databaseLogSendRate:        meter.Gauge("ag_db_log_send_rate"),
		databaseRedoQueue:          meter.Gauge("ag_db_redo_queue_size"),
		databaseRedoRate:           meter.Gauge("ag_db_redo_rate"),
		databaseFilestreamSendRate: meter.Gauge("ag_db_filestream_send_rate"),
		databaseSecondaryLag:       meter.Gauge("ag_db_secondary_lag_seconds"),

		clusterQuorum:      newStateSet(meter, "ag_cluster_quorum_state", agQuorumStates.names()...),
		clusterMember:      newStateSet(meter, "ag_cluster_member_state", agMemberStates.names()...),
		clusterMemberVotes: meter.Gauge("ag_cluster_member_quorum_votes"),

		pageRepairSuccessful: meter.Gauge("ag_page_repair_successful"),
		pageRepairFailed:     meter.Gauge("ag_page_repair_failed"),
	}
}

func newStateSet(meter metrix.SnapshotMeter, name string, states ...string) metrix.StateSetInstrument {
	return meter.StateSet(name, metrix.WithStateSetStates(states...))
}

func (m *metrics) databaseLabels(database string) metrix.LabelSet {
	return m.meter.LabelSet(label("database", database))
}

func (m *metrics) lockResourceLabels(resource string) metrix.LabelSet {
	return m.meter.LabelSet(label("resource", resource))
}

func (m *metrics) waitTypeLabels(waitType string) metrix.LabelSet {
	return m.meter.LabelSet(label("wait_type", waitType), label("wait_category", waitcategory.Of(waitType)))
}

func (m *metrics) jobLabels(job string) metrix.LabelSet {
	return m.meter.LabelSet(label("job_name", job))
}

func (m *metrics) publicationLabels(database, publication string) metrix.LabelSet {
	return m.meter.LabelSet(label("publisher_db", database), label("publication", publication))
}

func (m *metrics) agLabels(group string) metrix.LabelSet {
	return m.meter.LabelSet(label("ag_name", group))
}

func (m *metrics) agReplicaLabels(group, replica, availabilityMode, failoverMode string) metrix.LabelSet {
	return m.meter.LabelSet(
		label("ag_name", group),
		label("replica_server", replica),
		label("availability_mode", availabilityMode),
		label("failover_mode", failoverMode),
	)
}

func (m *metrics) agDatabaseLabels(group, replica, database string) metrix.LabelSet {
	return m.meter.LabelSet(
		label("ag_name", group),
		label("replica_server", replica),
		label("database", database),
	)
}

func (m *metrics) clusterMemberLabels(member string) metrix.LabelSet {
	return m.meter.LabelSet(label("cluster_member", member))
}

// label trims the value because SQL Server pads fixed-width names with spaces.
func label(key, value string) metrix.Label {
	return metrix.Label{
		Key:   key,
		Value: strings.TrimSpace(value),
	}
}
