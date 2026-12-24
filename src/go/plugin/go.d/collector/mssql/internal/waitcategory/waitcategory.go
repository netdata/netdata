// SPDX-License-Identifier: GPL-3.0-or-later

// Package waitcategory groups SQL Server wait types into the categories that charts and Functions show.
//
// The categories are the ones of Query Store. Microsoft documents them as exact names and name patterns in the
// "Wait categories mapping table" of sys.query_store_wait_stats.
package waitcategory

import "strings"

const (
	bufferIO         = "Buffer IO"
	bufferLatch      = "Buffer Latch"
	backup           = "Backup" // not a category of Query Store
	compilation      = "Compilation"
	cpu              = "CPU"
	fullTextSearch   = "Full Text Search"
	idle             = "Idle"
	latch            = "Latch"
	lock             = "Lock"
	logRateGovernor  = "Log Rate Governor"
	memory           = "Memory"
	mirroring        = "Mirroring"
	networkIO        = "Network IO"
	other            = "OTHER"
	otherDiskIO      = "Other Disk IO"
	parallelism      = "Parallelism"
	preemptive       = "Preemptive"
	replication      = "Replication"
	serviceBroker    = "Service Broker"
	sqlCLR           = "SQL CLR"
	tracing          = "Tracing"
	transaction      = "Transaction"
	transactionLogIO = "Tran Log IO"
	userWait         = "User Wait"
	workerThread     = "Worker Thread"
)

// byName has the exact names. They take precedence over the patterns.
var byName = map[string]string{
	"SOS_SCHEDULER_YIELD": cpu,

	"THREADPOOL": workerThread,

	"RESOURCE_SEMAPHORE_QUERY_COMPILE": compilation,

	"TRANSACTION_MUTEX": transaction,

	"CHECKPOINT_QUEUE":                 idle,
	"FT_IFTS_SCHEDULER_IDLE_WAIT":      idle,
	"LAZYWRITER_SLEEP":                 idle,
	"LOGMGR_QUEUE":                     idle,
	"ONDEMAND_TASK_QUEUE":              idle,
	"REQUEST_FOR_DEADLOCK_SEARCH":      idle,
	"SQLTRACE_BUFFER_FLUSH":            idle,
	"SQLTRACE_INCREMENTAL_FLUSH_SLEEP": idle,
	"SQLTRACE_WAIT_ENTRIES":            idle,
	"XE_DISPATCHER_WAIT":               idle,
	"XE_TIMER_EVENT":                   idle,

	"CHKPT":                 transactionLogIO,
	"LOGBUFFER":             transactionLogIO,
	"LOGMGR":                transactionLogIO,
	"LOGMGR_FLUSH":          transactionLogIO,
	"LOGMGR_PMM_LOG":        transactionLogIO,
	"LOGMGR_RESERVE_APPEND": transactionLogIO,
	"WRITELOG":              transactionLogIO,

	"ASYNC_NETWORK_IO":            networkIO,
	"EXTERNAL_SCRIPT_NETWORK_IOF": networkIO,
	"NET_WAITFOR_PACKET":          networkIO,
	"PROXY_NETWORK_IO":            networkIO,

	"CXCONSUMER":      parallelism,
	"CXPACKET":        parallelism,
	"CXSYNC_CONSUMER": parallelism,
	"CXSYNC_PORT":     parallelism,
	"EXCHANGE":        parallelism,

	"CMEMPARTITIONED":                memory,
	"CMEMTHREAD":                     memory,
	"EE_PMOLOCK":                     memory,
	"MEMORY_ALLOCATION_EXT":          memory,
	"MEMORY_GRANT_UPDATE":            memory,
	"RESERVED_MEMORY_ALLOCATION_EXT": memory,
	"RESOURCE_SEMAPHORE":             memory,

	"BROKER_RECEIVE_WAITFOR": userWait,
	"WAITFOR":                userWait,
	"WAIT_FOR_RESULTS":       userWait,

	"QUERY_TRACEOUT":                    tracing,
	"SQLTRACE_FILE_BUFFER":              tracing,
	"SQLTRACE_FILE_READ_IO_COMPLETION":  tracing,
	"SQLTRACE_FILE_WRITE_IO_COMPLETION": tracing,
	"SQLTRACE_LOCK":                     tracing,
	"SQLTRACE_PENDING_BUFFER_WRITERS":   tracing,
	"SQLTRACE_SHUTDOWN":                 tracing,
	"TRACEWRITE":                        tracing,
	"TRACE_EVTNOTIFF":                   tracing,

	"FT_COMPROWSET_RWLOCK":        fullTextSearch,
	"FT_IFTSHC_MUTEX":             fullTextSearch,
	"FT_IFTSISM_MUTEX":            fullTextSearch,
	"FT_IFTS_RWLOCK":              fullTextSearch,
	"FT_MASTER_MERGE":             fullTextSearch,
	"FT_MASTER_MERGE_COORDINATOR": fullTextSearch,
	"FT_METADATA_MUTEX":           fullTextSearch,
	"FT_PROPERTYLIST_CACHE":       fullTextSearch,
	"FT_RESTART_CRAWL":            fullTextSearch,
	"FULLTEXT GATHERER":           fullTextSearch,
	"MSSEARCH":                    fullTextSearch,
	"PWAIT_RESOURCE_SEMAPHORE_FT_PARALLEL_QUERY_SYNC": fullTextSearch,

	"ASYNC_IO_COMPLETION": otherDiskIO,
	"BACKUPIO":            otherDiskIO,
	"IO_COMPLETION":       otherDiskIO,
	"IO_QUEUE_LIMIT":      otherDiskIO,
	"IO_RETRY":            otherDiskIO,
	"WRITE_COMPLETION":    otherDiskIO,

	"FCB_REPLICA_READ":  replication,
	"FCB_REPLICA_WRITE": replication,
	"PWAIT_HADRSIM":     replication,
	"REPLICA_WRITES":    replication,

	"HADR_THROTTLE_LOG_RATE_GOVERNOR": logRateGovernor,
	"INSTANCE_LOG_RATE_GOVERNOR":      logRateGovernor,
	"LOG_RATE_GOVERNOR":               logRateGovernor,
	"POOL_LOG_RATE_GOVERNOR":          logRateGovernor,

	// Queries wait on these two when the buffer pool has no free page. The pattern SLEEP_% would call them idle.
	"SLEEP_BPOOL_STEAL":       memory,
	"SLEEP_BUFFERPOOL_HELPLW": memory,

	// The table of Query Store does not have these.
	"BACKUPBUFFER":                   otherDiskIO,
	"MSQL_DQ":                        networkIO,
	"MSQL_XP":                        networkIO,
	"OLEDB":                          networkIO,
	"PARALLEL_BACKUP_QUEUE":          backup,
	"PARALLEL_REDO_DRAIN_WORKER":     backup,
	"PARALLEL_REDO_LOG_CACHE":        backup,
	"PARALLEL_REDO_TRAN_LIST":        backup,
	"PARALLEL_REDO_WORKER_SYNC":      backup,
	"PARALLEL_REDO_WORKER_WAIT_WORK": backup,
	"RESOURCE_SEMAPHORE_MUTEX":       memory,
	"RESOURCE_SEMAPHORE_SMALL_QUERY": memory,
	"SOS_PHYS_PAGE_CACHE":            memory,
	"SOS_RESERVEDMEMBLOCKLIST":       memory,
	"SOS_VIRTUALMEMORY_LOW":          memory,
}

// byPrefix has the name patterns. The first match counts.
var byPrefix = []struct{ prefix, category string }{
	{"LCK_M_", lock},
	{"LATCH_", latch},
	{"PAGELATCH_", bufferLatch},
	{"PAGEIOLATCH_", bufferIO},
	{"PREEMPTIVE_", preemptive},
	{"SLEEP_", idle},
	{"HADR_", replication},
	{"PWAIT_HADR_", replication},
	{"REPL_", replication},
	{"SE_REPL_", replication},
	{"BROKER_", serviceBroker},
	{"DBMIRROR", mirroring},
	{"CLR", sqlCLR},
	{"SQLCLR", sqlCLR},
	{"DTC", transaction},
	{"MSQL_XACT_", transaction},
	{"TRAN_MARKLATCH_", transaction},
	{"XACT", transaction},
	{"RBIO_RG_", logRateGovernor},
	{"HTTP_", other}, // web requests, which the pattern HT% for hash tables would match
	{"HT", parallelism},
	{"BMP", parallelism},
	{"BP", parallelism},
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
	return other
}
