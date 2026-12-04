// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// serverInstruments are the instance-wide metrics, built once in New.
type serverInstruments struct {
	connUsed        metrix.SnapshotGauge
	connAvailable   metrix.SnapshotGauge
	connUtilization metrix.SnapshotGauge

	connStateActive               metrix.SnapshotGauge
	connStateIdle                 metrix.SnapshotGauge
	connStateIdleInTrans          metrix.SnapshotGauge
	connStateIdleInTransAborted   metrix.SnapshotGauge
	connStateFastpathFunctionCall metrix.SnapshotGauge
	connStateDisabled             metrix.SnapshotGauge

	locksUtilization metrix.SnapshotGauge
	databasesCount   metrix.SnapshotGauge
	uptime           metrix.SnapshotGauge

	checkpointsTimed    metrix.SnapshotCounter
	checkpointsReq      metrix.SnapshotCounter
	checkpointWriteTime metrix.SnapshotCounter
	checkpointSyncTime  metrix.SnapshotCounter
	buffersCheckpoint   metrix.SnapshotCounter
	buffersClean        metrix.SnapshotCounter
	maxwrittenClean     metrix.SnapshotCounter
	buffersBackend      metrix.SnapshotCounter
	buffersBackendFsync metrix.SnapshotCounter
	buffersAlloc        metrix.SnapshotCounter

	oldestXID                         metrix.SnapshotGauge
	percentTowardsWraparound          metrix.SnapshotGauge
	percentTowardsEmergencyAutovacuum metrix.SnapshotGauge

	walWrites            metrix.SnapshotCounter
	walWrittenFiles      metrix.SnapshotGauge
	walRecycledFiles     metrix.SnapshotGauge
	walArchiveFilesReady metrix.SnapshotGauge
	walArchiveFilesDone  metrix.SnapshotGauge

	autovacuumAnalyze       metrix.SnapshotGauge
	autovacuumVacuumAnalyze metrix.SnapshotGauge
	autovacuumVacuum        metrix.SnapshotGauge
	autovacuumVacuumFreeze  metrix.SnapshotGauge
	autovacuumBrinSummarize metrix.SnapshotGauge

	activeSessions [waitClassCount]metrix.SnapshotGauge

	// Indexed like catalogRelkinds.
	relkindCount [len(catalogRelkinds)]metrix.SnapshotGauge
	relkindSize  [len(catalogRelkinds)]metrix.SnapshotGauge

	xactTimeHist  metrix.SnapshotHistogram
	queryTimeHist metrix.SnapshotHistogram
}

// catalogRelkinds are the pg_class relkind codes in chart dimension order.
var catalogRelkinds = [...]string{"r", "i", "S", "t", "v", "m", "c", "f", "p", "I"}

func newServerInstruments(meter metrix.SnapshotMeter) *serverInstruments {
	si := &serverInstruments{
		connUsed:        meter.Gauge("server_connections_used"),
		connAvailable:   meter.Gauge("server_connections_available"),
		connUtilization: meter.Gauge("server_connections_utilization"),

		connStateActive:               meter.Gauge("server_connections_state_active"),
		connStateIdle:                 meter.Gauge("server_connections_state_idle"),
		connStateIdleInTrans:          meter.Gauge("server_connections_state_idle_in_transaction"),
		connStateIdleInTransAborted:   meter.Gauge("server_connections_state_idle_in_transaction_aborted"),
		connStateFastpathFunctionCall: meter.Gauge("server_connections_state_fastpath_function_call"),
		connStateDisabled:             meter.Gauge("server_connections_state_disabled"),

		locksUtilization: meter.Gauge("locks_utilization"),
		databasesCount:   meter.Gauge("databases_count"),
		uptime:           meter.Gauge("server_uptime"),

		checkpointsTimed:    meter.Counter("checkpoints_timed"),
		checkpointsReq:      meter.Counter("checkpoints_req"),
		checkpointWriteTime: meter.Counter("checkpoint_write_time"),
		checkpointSyncTime:  meter.Counter("checkpoint_sync_time"),
		buffersCheckpoint:   meter.Counter("buffers_checkpoint"),
		buffersClean:        meter.Counter("buffers_clean"),
		maxwrittenClean:     meter.Counter("maxwritten_clean"),
		buffersBackend:      meter.Counter("buffers_backend"),
		buffersBackendFsync: meter.Counter("buffers_backend_fsync"),
		buffersAlloc:        meter.Counter("buffers_alloc"),

		oldestXID:                         meter.Gauge("oldest_current_xid"),
		percentTowardsWraparound:          meter.Gauge("percent_towards_wraparound"),
		percentTowardsEmergencyAutovacuum: meter.Gauge("percent_towards_emergency_autovacuum"),

		walWrites:            meter.Counter("wal_writes"),
		walWrittenFiles:      meter.Gauge("wal_written_files"),
		walRecycledFiles:     meter.Gauge("wal_recycled_files"),
		walArchiveFilesReady: meter.Gauge("wal_archive_files_ready_count"),
		walArchiveFilesDone:  meter.Gauge("wal_archive_files_done_count"),

		autovacuumAnalyze:       meter.Gauge("autovacuum_analyze"),
		autovacuumVacuumAnalyze: meter.Gauge("autovacuum_vacuum_analyze"),
		autovacuumVacuum:        meter.Gauge("autovacuum_vacuum"),
		autovacuumVacuumFreeze:  meter.Gauge("autovacuum_vacuum_freeze"),
		autovacuumBrinSummarize: meter.Gauge("autovacuum_brin_summarize"),

		xactTimeHist:  meter.Histogram("transaction_running_time_hist"),
		queryTimeHist: meter.Histogram("query_running_time_hist"),
	}
	for i, kind := range catalogRelkinds {
		si.relkindCount[i] = meter.Gauge("catalog_relkind_" + kind + "_count")
		si.relkindSize[i] = meter.Gauge("catalog_relkind_" + kind + "_size")
	}
	for i, name := range waitClassNames {
		si.activeSessions[i] = meter.Gauge("active_sessions_" + name)
	}
	return si
}

// lockModes are the pg_locks modes in chart dimension order.
var lockModes = [...]string{
	"AccessShareLock",
	"RowShareLock",
	"RowExclusiveLock",
	"ShareUpdateExclusiveLock",
	"ShareLock",
	"ShareRowExclusiveLock",
	"ExclusiveLock",
	"AccessExclusiveLock",
}

// dbInstruments belong to one database; they live as long as its dbMetrics.
type dbInstruments struct {
	numBackends            metrix.SnapshotGauge
	numBackendsUtilization metrix.SnapshotGauge
	xactCommit             metrix.SnapshotCounter
	xactRollback           metrix.SnapshotCounter
	xactCommitPerc         metrix.SnapshotGauge
	xactRollbackPerc       metrix.SnapshotGauge
	blksRead               metrix.SnapshotCounter
	blksHit                metrix.SnapshotCounter
	blksReadPerc           metrix.SnapshotGauge
	tupReturned            metrix.SnapshotCounter
	tupFetched             metrix.SnapshotCounter
	tupFetchedPerc         metrix.SnapshotGauge
	tupInserted            metrix.SnapshotCounter
	tupUpdated             metrix.SnapshotCounter
	tupDeleted             metrix.SnapshotCounter
	tempFiles              metrix.SnapshotCounter
	tempBytes              metrix.SnapshotCounter
	deadlocks              metrix.SnapshotCounter
	size                   metrix.SnapshotGauge

	conflicts       metrix.SnapshotCounter
	conflTablespace metrix.SnapshotCounter
	conflLock       metrix.SnapshotCounter
	conflSnapshot   metrix.SnapshotCounter
	conflBufferpin  metrix.SnapshotCounter
	conflDeadlock   metrix.SnapshotCounter

	// Indexed like lockModes.
	locksHeld    [len(lockModes)]metrix.SnapshotGauge
	locksAwaited [len(lockModes)]metrix.SnapshotGauge

	activeSessions [waitClassCount]metrix.SnapshotGauge
}

func newDBInstruments(meter metrix.SnapshotMeter, name string) *dbInstruments {
	meter = meter.WithLabels(metrix.Label{Key: "database", Value: name})
	di := &dbInstruments{
		numBackends:            meter.Gauge("db_numbackends"),
		numBackendsUtilization: meter.Gauge("db_numbackends_utilization"),
		xactCommit:             meter.Counter("db_xact_commit"),
		xactRollback:           meter.Counter("db_xact_rollback"),
		xactCommitPerc:         meter.Gauge("db_xact_commit_perc", metrix.WithFloat(true)),
		xactRollbackPerc:       meter.Gauge("db_xact_rollback_perc", metrix.WithFloat(true)),
		blksRead:               meter.Counter("db_blks_read"),
		blksHit:                meter.Counter("db_blks_hit"),
		blksReadPerc:           meter.Gauge("db_blks_read_perc"),
		tupReturned:            meter.Counter("db_tup_returned"),
		tupFetched:             meter.Counter("db_tup_fetched"),
		tupFetchedPerc:         meter.Gauge("db_tup_fetched_perc"),
		tupInserted:            meter.Counter("db_tup_inserted"),
		tupUpdated:             meter.Counter("db_tup_updated"),
		tupDeleted:             meter.Counter("db_tup_deleted"),
		tempFiles:              meter.Counter("db_temp_files"),
		tempBytes:              meter.Counter("db_temp_bytes"),
		deadlocks:              meter.Counter("db_deadlocks"),
		size:                   meter.Gauge("db_size"),

		conflicts:       meter.Counter("db_conflicts"),
		conflTablespace: meter.Counter("db_confl_tablespace"),
		conflLock:       meter.Counter("db_confl_lock"),
		conflSnapshot:   meter.Counter("db_confl_snapshot"),
		conflBufferpin:  meter.Counter("db_confl_bufferpin"),
		conflDeadlock:   meter.Counter("db_confl_deadlock"),
	}
	for i, mode := range lockModes {
		di.locksHeld[i] = meter.Gauge("db_lock_mode_" + mode + "_held")
		di.locksAwaited[i] = meter.Gauge("db_lock_mode_" + mode + "_awaited")
	}
	for i, name := range waitClassNames {
		di.activeSessions[i] = meter.Gauge("db_active_sessions_" + name)
	}
	return di
}

// tableInstruments belong to one table; they live as long as its tableMetrics and are rebuilt when its labels change.
type tableInstruments struct {
	parentName string

	seqScan            metrix.SnapshotCounter
	seqTupRead         metrix.SnapshotCounter
	idxScan            metrix.SnapshotCounter
	idxTupFetch        metrix.SnapshotCounter
	nLiveTup           metrix.SnapshotGauge
	nDeadTup           metrix.SnapshotGauge
	nDeadTupPerc       metrix.SnapshotGauge
	nTupIns            metrix.SnapshotCounter
	nTupUpd            metrix.SnapshotCounter
	nTupDel            metrix.SnapshotCounter
	nTupHotUpd         metrix.SnapshotCounter
	nTupHotUpdPerc     metrix.SnapshotGauge
	lastAutoVacuumAgo  metrix.SnapshotGauge
	lastVacuumAgo      metrix.SnapshotGauge
	lastAutoAnalyzeAgo metrix.SnapshotGauge
	lastAnalyzeAgo     metrix.SnapshotGauge
	totalSize          metrix.SnapshotGauge
	bloatSize          metrix.SnapshotGauge
	bloatSizePerc      metrix.SnapshotGauge
	nullColumns        metrix.SnapshotGauge

	heap  tableIOInstruments
	idx   tableIOInstruments
	toast tableIOInstruments
	tidx  tableIOInstruments
}

type tableIOInstruments struct {
	read     metrix.SnapshotCounter
	hit      metrix.SnapshotCounter
	readPerc metrix.SnapshotGauge
}

func newTableInstruments(meter metrix.SnapshotMeter, m *tableMetrics) *tableInstruments {
	meter = meter.WithLabels(
		metrix.Label{Key: "database", Value: m.db},
		metrix.Label{Key: "schema", Value: m.schema},
		metrix.Label{Key: "table", Value: m.name},
		metrix.Label{Key: "parent_table", Value: m.parentName},
	)
	return &tableInstruments{
		parentName: m.parentName,

		seqScan:            meter.Counter("table_seq_scan"),
		seqTupRead:         meter.Counter("table_seq_tup_read"),
		idxScan:            meter.Counter("table_idx_scan"),
		idxTupFetch:        meter.Counter("table_idx_tup_fetch"),
		nLiveTup:           meter.Gauge("table_n_live_tup"),
		nDeadTup:           meter.Gauge("table_n_dead_tup"),
		nDeadTupPerc:       meter.Gauge("table_n_dead_tup_perc"),
		nTupIns:            meter.Counter("table_n_tup_ins"),
		nTupUpd:            meter.Counter("table_n_tup_upd"),
		nTupDel:            meter.Counter("table_n_tup_del"),
		nTupHotUpd:         meter.Counter("table_n_tup_hot_upd"),
		nTupHotUpdPerc:     meter.Gauge("table_n_tup_hot_upd_perc"),
		lastAutoVacuumAgo:  meter.Gauge("table_last_autovacuum_ago"),
		lastVacuumAgo:      meter.Gauge("table_last_vacuum_ago"),
		lastAutoAnalyzeAgo: meter.Gauge("table_last_autoanalyze_ago"),
		lastAnalyzeAgo:     meter.Gauge("table_last_analyze_ago"),
		totalSize:          meter.Gauge("table_total_size"),
		bloatSize:          meter.Gauge("table_bloat_size"),
		bloatSizePerc:      meter.Gauge("table_bloat_size_perc"),
		nullColumns:        meter.Gauge("table_null_columns"),

		heap:  newTableIOInstruments(meter, "table_heap_blks"),
		idx:   newTableIOInstruments(meter, "table_idx_blks"),
		toast: newTableIOInstruments(meter, "table_toast_blks"),
		tidx:  newTableIOInstruments(meter, "table_tidx_blks"),
	}
}

func newTableIOInstruments(meter metrix.SnapshotMeter, prefix string) tableIOInstruments {
	return tableIOInstruments{
		read:     meter.Counter(prefix + "_read"),
		hit:      meter.Counter(prefix + "_hit"),
		readPerc: meter.Gauge(prefix + "_read_perc"),
	}
}

// indexInstruments belong to one index; they live as long as its indexMetrics and are rebuilt when its labels change.
type indexInstruments struct {
	parentTable string

	size          metrix.SnapshotGauge
	bloatSize     metrix.SnapshotGauge
	bloatSizePerc metrix.SnapshotGauge
	usageStatus   metrix.StateSetInstrument
}

const (
	indexUsageUsed   = "used"
	indexUsageUnused = "unused"
)

func newIndexInstruments(meter metrix.SnapshotMeter, m *indexMetrics) *indexInstruments {
	meter = meter.WithLabels(
		metrix.Label{Key: "database", Value: m.db},
		metrix.Label{Key: "schema", Value: m.schema},
		metrix.Label{Key: "table", Value: m.table},
		metrix.Label{Key: "parent_table", Value: m.parentTable},
		metrix.Label{Key: "index", Value: m.name},
	)
	return &indexInstruments{
		parentTable: m.parentTable,

		size:          meter.Gauge("index_size"),
		bloatSize:     meter.Gauge("index_bloat_size"),
		bloatSizePerc: meter.Gauge("index_bloat_size_perc"),
		usageStatus: meter.StateSet("index_usage_status",
			metrix.WithStateSetStates(indexUsageUsed, indexUsageUnused),
			metrix.WithStateSetMode(metrix.ModeEnum),
		),
	}
}

// replAppInstruments belong to one standby application; they live as long as its replStandbyAppMetrics.
type replAppInstruments struct {
	walSentDelta   metrix.SnapshotGauge
	walWriteDelta  metrix.SnapshotGauge
	walFlushDelta  metrix.SnapshotGauge
	walReplayDelta metrix.SnapshotGauge
	walWriteLag    metrix.SnapshotGauge
	walFlushLag    metrix.SnapshotGauge
	walReplayLag   metrix.SnapshotGauge
}

func newReplAppInstruments(meter metrix.SnapshotMeter, name string) *replAppInstruments {
	meter = meter.WithLabels(metrix.Label{Key: "application", Value: name})
	return &replAppInstruments{
		walSentDelta:   meter.Gauge("repl_standby_app_wal_sent_lag_size"),
		walWriteDelta:  meter.Gauge("repl_standby_app_wal_write_lag_size"),
		walFlushDelta:  meter.Gauge("repl_standby_app_wal_flush_lag_size"),
		walReplayDelta: meter.Gauge("repl_standby_app_wal_replay_lag_size"),
		walWriteLag:    meter.Gauge("repl_standby_app_wal_write_lag_time"),
		walFlushLag:    meter.Gauge("repl_standby_app_wal_flush_lag_time"),
		walReplayLag:   meter.Gauge("repl_standby_app_wal_replay_lag_time"),
	}
}

// replSlotInstruments belong to one replication slot; they live as long as its replSlotMetrics.
type replSlotInstruments struct {
	walKeep metrix.SnapshotGauge
	files   metrix.SnapshotGauge
}

func newReplSlotInstruments(meter metrix.SnapshotMeter, name string) *replSlotInstruments {
	meter = meter.WithLabels(metrix.Label{Key: "slot", Value: name})
	return &replSlotInstruments{
		walKeep: meter.Gauge("repl_slot_replslot_wal_keep"),
		files:   meter.Gauge("repl_slot_replslot_files"),
	}
}

// statementInstruments are the server-wide pg_stat_statements measure sets. Snapshot measure-set gauges accept NaN,
// an empty value that keeps the chart while a window cannot be measured.
type statementInstruments struct {
	server  metrix.SnapshotMeasureSetGauge
	entries metrix.SnapshotMeasureSetGauge
	dealloc metrix.SnapshotMeasureSetGauge
}

func newStatementInstruments(meter metrix.SnapshotMeter) *statementInstruments {
	return &statementInstruments{
		server:  meter.MeasureSetGauge("queries", statementFields(serverStatementFieldCount)),
		entries: meter.MeasureSetGauge("statements_entries", floatFields("used", "available")),
		dealloc: meter.MeasureSetGauge("statements_dealloc", floatFields("evictions")),
	}
}

// newSelectedStatementInstrument belongs to one selected statement; it lives as long as its selectedStatement.
func newSelectedStatementInstrument(
	meter metrix.SnapshotMeter,
	key statementKey,
	st *selectedStatement,
) metrix.SnapshotMeasureSetGauge {
	meter = meter.WithLabels(
		metrix.Label{Key: "database_oid", Value: strconv.FormatUint(uint64(key.dbid), 10)},
		metrix.Label{Key: "user_oid", Value: strconv.FormatUint(uint64(key.userid), 10)},
		metrix.Label{Key: "queryid", Value: strconv.FormatInt(key.queryid, 10)},
		metrix.Label{Key: "database", Value: st.database},
		metrix.Label{Key: "user", Value: st.user},
	)
	return meter.MeasureSetGauge("statement", statementFields(statementFieldCount))
}

func statementFields(n int) metrix.InstrumentOption {
	return floatFields(statementFieldNames[:n]...)
}

func floatFields(names ...string) metrix.InstrumentOption {
	fields := make([]metrix.MeasureFieldSpec, len(names))
	for i, name := range names {
		fields[i] = metrix.MeasureFieldSpec{Name: name, Float: true}
	}
	return metrix.WithMeasureSetFields(fields...)
}
