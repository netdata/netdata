// SPDX-License-Identifier: GPL-3.0-or-later

// Package waitcategory groups SQL Server wait types into the categories that charts and Functions show.
//
// The categories are the ones of Query Store. Microsoft documents them as exact names and name patterns in the
// "Wait categories mapping table" of sys.query_store_wait_stats.
package waitcategory

import "strings"

const (
	BufferIO         = "Buffer IO"
	BufferLatch      = "Buffer Latch"
	Backup           = "Backup" // not a category of Query Store
	Compilation      = "Compilation"
	CPU              = "CPU"
	FullTextSearch   = "Full Text Search"
	Idle             = "Idle"
	Latch            = "Latch"
	Lock             = "Lock"
	LogRateGovernor  = "Log Rate Governor"
	Memory           = "Memory"
	Mirroring        = "Mirroring"
	NetworkIO        = "Network IO"
	Other            = "OTHER"
	OtherDiskIO      = "Other Disk IO"
	Parallelism      = "Parallelism"
	Preemptive       = "Preemptive"
	Replication      = "Replication"
	ServiceBroker    = "Service Broker"
	SQLCLR           = "SQL CLR"
	Tracing          = "Tracing"
	Transaction      = "Transaction"
	TransactionLogIO = "Tran Log IO"
	UserWait         = "User Wait"
	WorkerThread     = "Worker Thread"
)

// byName has the exact names. They take precedence over the patterns.
var byName = map[string]string{
	"SOS_SCHEDULER_YIELD": CPU,

	"THREADPOOL": WorkerThread,

	"RESOURCE_SEMAPHORE_QUERY_COMPILE": Compilation,

	"TRANSACTION_MUTEX": Transaction,

	"CHECKPOINT_QUEUE":                 Idle,
	"FT_IFTS_SCHEDULER_IDLE_WAIT":      Idle,
	"LAZYWRITER_SLEEP":                 Idle,
	"LOGMGR_QUEUE":                     Idle,
	"ONDEMAND_TASK_QUEUE":              Idle,
	"REQUEST_FOR_DEADLOCK_SEARCH":      Idle,
	"SQLTRACE_BUFFER_FLUSH":            Idle,
	"SQLTRACE_INCREMENTAL_FLUSH_SLEEP": Idle,
	"SQLTRACE_WAIT_ENTRIES":            Idle,
	"XE_DISPATCHER_WAIT":               Idle,
	"XE_TIMER_EVENT":                   Idle,

	"CHKPT":                 TransactionLogIO,
	"LOGBUFFER":             TransactionLogIO,
	"LOGMGR":                TransactionLogIO,
	"LOGMGR_FLUSH":          TransactionLogIO,
	"LOGMGR_PMM_LOG":        TransactionLogIO,
	"LOGMGR_RESERVE_APPEND": TransactionLogIO,
	"WRITELOG":              TransactionLogIO,

	"ASYNC_NETWORK_IO":            NetworkIO,
	"EXTERNAL_SCRIPT_NETWORK_IOF": NetworkIO,
	"NET_WAITFOR_PACKET":          NetworkIO,
	"PROXY_NETWORK_IO":            NetworkIO,

	"CXCONSUMER":      Parallelism,
	"CXPACKET":        Parallelism,
	"CXSYNC_CONSUMER": Parallelism,
	"CXSYNC_PORT":     Parallelism,
	"EXCHANGE":        Parallelism,

	"CMEMPARTITIONED":                Memory,
	"CMEMTHREAD":                     Memory,
	"EE_PMOLOCK":                     Memory,
	"MEMORY_ALLOCATION_EXT":          Memory,
	"MEMORY_GRANT_UPDATE":            Memory,
	"RESERVED_MEMORY_ALLOCATION_EXT": Memory,
	"RESOURCE_SEMAPHORE":             Memory,

	"BROKER_RECEIVE_WAITFOR": UserWait,
	"WAITFOR":                UserWait,
	"WAIT_FOR_RESULTS":       UserWait,

	"QUERY_TRACEOUT":                    Tracing,
	"SQLTRACE_FILE_BUFFER":              Tracing,
	"SQLTRACE_FILE_READ_IO_COMPLETION":  Tracing,
	"SQLTRACE_FILE_WRITE_IO_COMPLETION": Tracing,
	"SQLTRACE_LOCK":                     Tracing,
	"SQLTRACE_PENDING_BUFFER_WRITERS":   Tracing,
	"SQLTRACE_SHUTDOWN":                 Tracing,
	"TRACEWRITE":                        Tracing,
	"TRACE_EVTNOTIFF":                   Tracing,

	"FT_COMPROWSET_RWLOCK":        FullTextSearch,
	"FT_IFTSHC_MUTEX":             FullTextSearch,
	"FT_IFTSISM_MUTEX":            FullTextSearch,
	"FT_IFTS_RWLOCK":              FullTextSearch,
	"FT_MASTER_MERGE":             FullTextSearch,
	"FT_MASTER_MERGE_COORDINATOR": FullTextSearch,
	"FT_METADATA_MUTEX":           FullTextSearch,
	"FT_PROPERTYLIST_CACHE":       FullTextSearch,
	"FT_RESTART_CRAWL":            FullTextSearch,
	"FULLTEXT GATHERER":           FullTextSearch,
	"MSSEARCH":                    FullTextSearch,
	"PWAIT_RESOURCE_SEMAPHORE_FT_PARALLEL_QUERY_SYNC": FullTextSearch,

	"ASYNC_IO_COMPLETION": OtherDiskIO,
	"BACKUPIO":            OtherDiskIO,
	"IO_COMPLETION":       OtherDiskIO,
	"IO_QUEUE_LIMIT":      OtherDiskIO,
	"IO_RETRY":            OtherDiskIO,
	"WRITE_COMPLETION":    OtherDiskIO,

	"FCB_REPLICA_READ":  Replication,
	"FCB_REPLICA_WRITE": Replication,
	"PWAIT_HADRSIM":     Replication,
	"REPLICA_WRITES":    Replication,

	"HADR_THROTTLE_LOG_RATE_GOVERNOR": LogRateGovernor,
	"INSTANCE_LOG_RATE_GOVERNOR":      LogRateGovernor,
	"LOG_RATE_GOVERNOR":               LogRateGovernor,
	"POOL_LOG_RATE_GOVERNOR":          LogRateGovernor,

	// Queries wait on these two when the buffer pool has no free page. The pattern SLEEP_% would call them idle.
	"SLEEP_BPOOL_STEAL":       Memory,
	"SLEEP_BUFFERPOOL_HELPLW": Memory,

	// The table of Query Store does not have these.
	"BACKUPBUFFER":                   OtherDiskIO,
	"MSQL_DQ":                        NetworkIO,
	"MSQL_XP":                        NetworkIO,
	"OLEDB":                          NetworkIO,
	"PARALLEL_BACKUP_QUEUE":          Backup,
	"PARALLEL_REDO_DRAIN_WORKER":     Backup,
	"PARALLEL_REDO_LOG_CACHE":        Backup,
	"PARALLEL_REDO_TRAN_LIST":        Backup,
	"PARALLEL_REDO_WORKER_SYNC":      Backup,
	"PARALLEL_REDO_WORKER_WAIT_WORK": Backup,
	"RESOURCE_SEMAPHORE_MUTEX":       Memory,
	"RESOURCE_SEMAPHORE_SMALL_QUERY": Memory,
	"SOS_PHYS_PAGE_CACHE":            Memory,
	"SOS_RESERVEDMEMBLOCKLIST":       Memory,
	"SOS_VIRTUALMEMORY_LOW":          Memory,
}

// byPrefix has the name patterns. The first match counts.
var byPrefix = []struct{ prefix, category string }{
	{"LCK_M_", Lock},
	{"LATCH_", Latch},
	{"PAGELATCH_", BufferLatch},
	{"PAGEIOLATCH_", BufferIO},
	{"PREEMPTIVE_", Preemptive},
	{"SLEEP_", Idle},
	{"HADR_", Replication},
	{"PWAIT_HADR_", Replication},
	{"REPL_", Replication},
	{"SE_REPL_", Replication},
	{"BROKER_", ServiceBroker},
	{"DBMIRROR", Mirroring},
	{"CLR", SQLCLR},
	{"SQLCLR", SQLCLR},
	{"DTC", Transaction},
	{"MSQL_XACT_", Transaction},
	{"TRAN_MARKLATCH_", Transaction},
	{"XACT", Transaction},
	{"RBIO_RG_", LogRateGovernor},
	{"HTTP_", Other}, // web requests, which the pattern HT% for hash tables would match
	{"HT", Parallelism},
	{"BMP", Parallelism},
	{"BP", Parallelism},
}

// Of returns the category of a wait type, or "OTHER" for a type without one.
func Of(waitType string) string {
	if category, ok := byName[waitType]; ok {
		return category
	}
	for _, rule := range byPrefix {
		if strings.HasPrefix(waitType, rule.prefix) {
			return rule.category
		}
	}
	return Other
}

// idleByName has waits of a session that has nothing to do, in categories that also have real waits.
var idleByName = map[string]bool{
	"SP_SERVER_DIAGNOSTICS_SLEEP": true,
	"TRACEWRITE":                  true, // the client of a trace waits for events
	"XE_LIVE_TARGET_TVF":          true, // the client of an Extended Events session waits for events
}

// Activity is what a task does, as the active sessions chart groups it.
type Activity int

// When the tasks of a session or of a parallel query do different things, the lowest activity counts.
// Waiting for other workers comes last because it says nothing about what holds them up.
const (
	ActivityCPU Activity = iota
	ActivityLock
	ActivityBufferIO
	ActivityTransactionLogIO
	ActivityOtherDiskIO
	ActivityNetworkIO
	ActivityLatch
	ActivityBufferLatch
	ActivityMemory
	ActivityPreemptive
	ActivityReplication
	ActivityOther
	ActivityParallelism
	ActivityIdle
)

var activityByCategory = map[string]Activity{
	CPU:              ActivityCPU,
	Lock:             ActivityLock,
	BufferIO:         ActivityBufferIO,
	TransactionLogIO: ActivityTransactionLogIO,
	OtherDiskIO:      ActivityOtherDiskIO,
	NetworkIO:        ActivityNetworkIO,
	Latch:            ActivityLatch,
	BufferLatch:      ActivityBufferLatch,
	Memory:           ActivityMemory,
	Preemptive:       ActivityPreemptive,
	Replication:      ActivityReplication,
	Parallelism:      ActivityParallelism,
	Idle:             ActivityIdle,
	UserWait:         ActivityIdle, // the query asked to wait
}

// ActivityOf returns the activity of a task. One without a wait type runs or is ready for a CPU. The less common wait
// categories count together as ActivityOther.
func ActivityOf(waitType string) Activity {
	if waitType == "" {
		return ActivityCPU
	}
	if idleByName[waitType] {
		return ActivityIdle
	}
	if activity, ok := activityByCategory[Of(waitType)]; ok {
		return activity
	}
	return ActivityOther
}
