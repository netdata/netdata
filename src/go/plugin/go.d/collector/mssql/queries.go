// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import "strings"

const serverInfoColumns = `
  CONVERT(nvarchar(128), SERVERPROPERTY('ProductVersion')) AS version,
  CONVERT(int, SERVERPROPERTY('EngineEdition')) AS engine_edition`

const queryServerInfo = "SELECT" + serverInfoColumns + ";"

// queryCheckInstanceViews fails when an instance-level view that collection needs is not
// readable. It returns no rows.
const queryCheckInstanceViews = `
SELECT TOP (0) 1 FROM sys.dm_os_process_memory;
SELECT TOP (0) 1 FROM sys.dm_os_sys_memory;
SELECT TOP (0) 1 FROM sys.dm_exec_sessions;
SELECT TOP (0) 1 FROM sys.dm_exec_requests;
SELECT TOP (0) 1 FROM sys.dm_os_tasks;
SELECT TOP (0) 1 FROM sys.dm_os_workers;
SELECT TOP (0) 1 FROM sys.dm_os_sys_info;
SELECT TOP (0) 1 FROM sys.dm_tran_session_transactions;
SELECT TOP (0) 1 FROM sys.dm_tran_active_transactions;
SELECT TOP (0) 1 FROM sys.dm_tran_locks;
SELECT TOP (0) 1 FROM sys.dm_os_wait_stats;
SELECT TOP (0) 1 FROM sys.dm_io_virtual_file_stats(NULL, NULL);
SELECT TOP (0) 1 FROM sys.databases;
SELECT TOP (0) 1 FROM sys.master_files;
`

const querySessions = `
SELECT
  (SELECT sqlserver_start_time FROM sys.dm_os_sys_info) AS server_start,
  SUM(CASE WHEN is_user_process = 1 THEN 1 ELSE 0 END) AS user_connections,
  SUM(CASE WHEN is_user_process = 0 THEN 1 ELSE 0 END) AS system_connections,` + serverInfoColumns + `
FROM sys.dm_exec_sessions;
`

// queryActiveSessions returns the waits of every session that runs a request, with an empty wait type
// for a task that does not wait. The rows of workers come from parallel queries, whose request shows
// only the wait of the coordinator. They include workers of system sessions, which have no user row.
const queryActiveSessions = `
SELECT r.session_id, CAST(1 AS bit) AS is_user, COALESCE(r.wait_type, N'') AS wait_type
FROM sys.dm_exec_requests AS r
INNER JOIN sys.dm_exec_sessions AS s ON s.session_id = r.session_id
WHERE s.is_user_process = 1 AND r.session_id <> @@SPID
UNION
SELECT t.session_id, CAST(0 AS bit), CASE WHEN w.state = N'SUSPENDED' THEN w.last_wait_type ELSE N'' END
FROM sys.dm_os_tasks AS t
INNER HASH JOIN sys.dm_os_workers AS w ON w.worker_address = t.worker_address
WHERE t.exec_context_id > 0;
`

// querySchedulers leaves out the hidden schedulers, which run internal work, and the one that is
// reserved for the dedicated administrator connection.
const querySchedulers = "SELECT i.process_user_time_ms, i.process_kernel_time_ms, " + schedulerColumns
const querySchedulersWithoutCPU = "SELECT NULL, NULL, " + schedulerColumns

const schedulerColumns = `
  s.runnable_tasks,
  s.busiest_runnable_tasks,
  s.queued_tasks,
  s.active_workers,
  i.max_workers_count,
  i.sqlserver_start_time
FROM sys.dm_os_sys_info AS i
CROSS JOIN (
  SELECT
    SUM(CAST(runnable_tasks_count AS bigint)) AS runnable_tasks,
    MAX(runnable_tasks_count) AS busiest_runnable_tasks,
    SUM(work_queue_count) AS queued_tasks,
    SUM(CAST(active_workers_count AS bigint)) AS active_workers
  FROM sys.dm_os_schedulers
  WHERE status = N'VISIBLE ONLINE'
) AS s;
`

const queryBatchRequests = `
SELECT cntr_value
FROM sys.dm_os_performance_counters
WHERE counter_name = 'Batch Requests/sec'
  AND object_name LIKE '%SQL Statistics%';
`

const queryCompilations = `
SELECT counter_name, cntr_value
FROM sys.dm_os_performance_counters
WHERE object_name LIKE '%SQL Statistics%'
  AND counter_name IN (
    'SQL Compilations/sec',
    'SQL Re-Compilations/sec',
    'Auto-Param Attempts/sec',
    'Safe Auto-Params/sec',
    'Failed Auto-Params/sec'
  );
`

const querySQLErrors = `
SELECT cntr_value
FROM sys.dm_os_performance_counters
WHERE object_name LIKE '%SQL Errors%'
  AND instance_name = '_Total'
  AND counter_name = 'Errors/sec';
`

const queryBufferManager = `
SELECT counter_name, cntr_value
FROM sys.dm_os_performance_counters
WHERE object_name LIKE '%Buffer Manager%'
  AND counter_name IN (
    'Page reads/sec',
    'Page writes/sec',
    'Buffer cache hit ratio',
    'Buffer cache hit ratio base',
    'Checkpoint pages/sec',
    'Page life expectancy',
    'Lazy writes/sec',
    'Page lookups/sec'
  );
`

const queryMemoryManager = `
SELECT counter_name, cntr_value
FROM sys.dm_os_performance_counters
WHERE object_name LIKE '%Memory Manager%'
  AND counter_name IN (
    'Total Server Memory (KB)',
    'Connection Memory (KB)',
    'Memory Grants Pending',
    'External benefit of memory'
  );
`

const queryPageSplits = `
SELECT cntr_value
FROM sys.dm_os_performance_counters
WHERE object_name LIKE '%Access Methods%'
  AND counter_name = 'Page Splits/sec';
`

const queryProcessMemory = `
SELECT
  physical_memory_in_use_kb * 1024 AS resident_memory_bytes,
  virtual_address_space_committed_kb * 1024 AS virtual_memory_bytes,
  memory_utilization_percentage,
  page_fault_count
FROM sys.dm_os_process_memory;
`

const queryOSMemory = `
SELECT
  (total_physical_memory_kb - available_physical_memory_kb) * 1024 AS os_memory_used_bytes,
  available_physical_memory_kb * 1024 AS os_memory_available_bytes,
  (total_page_file_kb - available_page_file_kb) * 1024 AS os_pagefile_used_bytes,
  available_page_file_kb * 1024 AS os_pagefile_available_bytes
FROM sys.dm_os_sys_memory;
`

// queryTempdbSpace sums the parts of the data files of tempdb. Its log is not included.
const queryTempdbSpace = `
SELECT
  SUM(user_object_reserved_page_count) * 8192 AS user_objects,
  SUM(internal_object_reserved_page_count) * 8192 AS internal_objects,
  SUM(version_store_reserved_page_count) * 8192 AS version_store,
  SUM(mixed_extent_page_count) * 8192 AS mixed_extents,
  SUM(unallocated_extent_page_count) * 8192 AS free
FROM tempdb.sys.dm_db_file_space_usage;
`

const queryDatabaseCounters = `
SELECT
  RTRIM(instance_name) AS database_name,
  counter_name,
  cntr_value
FROM sys.dm_os_performance_counters
WHERE object_name LIKE '%Databases%'
  AND instance_name NOT IN ('_Total', 'mssqlsystemresource')
  AND counter_name IN (
    'Active Transactions',
    'Transactions/sec',
    'Write Transactions/sec',
    'Backup/Restore Throughput/sec',
    'Log Bytes Flushed/sec',
    'Log Flushes/sec'
  );
`

const queryDatabaseSize = `
SELECT
  DB_NAME(database_id) AS database_name,
  SUM(CAST(size AS BIGINT)) * 8 * 1024 AS size_bytes
FROM sys.master_files
WHERE type = 0 -- data files only
  AND database_id > 4 -- exclude system databases
GROUP BY database_id;
`

// queryDatabaseStatus uses READPAST because CREATE DATABASE locks the row of the new database
// until it ends. A plain read, or one with NOLOCK, waits for it and fails the whole cycle.
// A database that is being restored is not locked, so it stays visible.
const queryDatabaseStatus = `
SELECT name, state, is_read_only
FROM sys.databases WITH (READPAST);
`

// queryDatabaseIO reads the counters of the user databases and tempdb since the start of the server.
// Without the hint, SQL Server can read every row of sys.master_files again for each file, which takes
// more than a second with 100 databases.
const queryDatabaseIO = `
SELECT
  io.database_id,
  DB_NAME(io.database_id) AS database_name,
  io.sample_ms,
  io.file_id,
  f.file_guid,
  io.file_handle,
  f.type,
  io.num_of_reads,
  io.io_stall_read_ms,
  io.num_of_writes,
  io.io_stall_write_ms
FROM sys.dm_io_virtual_file_stats(NULL, NULL) AS io
INNER HASH JOIN sys.master_files AS f ON f.database_id = io.database_id AND f.file_id = io.file_id
WHERE io.database_id > 4 OR io.database_id = 2; -- user databases and tempdb
`

const queryDatabaseLogGrowths = `
SELECT
  RTRIM(instance_name) AS database_name,
  cntr_value
FROM sys.dm_os_performance_counters
WHERE object_name LIKE '%Databases%'
  AND counter_name = 'Log Growths'
  AND instance_name NOT IN ('_Total', 'mssqlsystemresource');
`

// queryDatabaseLogCounters uses READPAST for the reason given at queryDatabaseStatus.
const queryDatabaseLogCounters = `
SELECT
  RTRIM(pc.instance_name) AS database_name,
  RTRIM(pc.counter_name) AS counter_name,
  pc.cntr_value
FROM sys.dm_os_performance_counters AS pc
INNER JOIN sys.databases AS d WITH (READPAST)
  ON d.database_id = DB_ID(RTRIM(pc.instance_name))
WHERE pc.object_name LIKE '%Databases%'
  AND pc.instance_name NOT IN ('_Total', 'mssqlsystemresource')
  AND d.database_id > 4
  AND pc.counter_name IN (
    'Log File(s) Size (KB)',
    'Log File(s) Used Size (KB)',
    'Log Truncations',
    'Log Shrinks'
  );
`

// queryLockStats reads counters whose instance is a lock resource type, not a database.
const queryLockStats = `
SELECT
  RTRIM(instance_name) AS resource_type,
  counter_name,
  cntr_value
FROM sys.dm_os_performance_counters
WHERE object_name LIKE '%Locks%'
  AND instance_name NOT IN ('_Total')
  AND counter_name IN (
    'Number of Deadlocks/sec',
    'Lock Waits/sec',
    'Lock Timeouts/sec',
    'Lock Requests/sec'
  );
`

const queryLocksByResource = `
SELECT
  resource_type,
  COUNT(*) AS lock_count
FROM sys.dm_tran_locks
WHERE resource_database_id > 4 -- exclude system databases
GROUP BY resource_type;
`

// queryWaitStats leaves out idle and background waits, which would hide the waits of the workload.
const queryWaitStats = `
SELECT
  ws.[wait_type],
  ws.[wait_time_ms] AS total_wait_ms,
  ws.[wait_time_ms] - ws.[signal_wait_time_ms] AS resource_wait_ms,
  ws.[signal_wait_time_ms] AS signal_wait_ms,
  ws.[max_wait_time_ms] AS max_wait_ms,
  ws.[waiting_tasks_count] AS waiting_tasks
FROM sys.dm_os_wait_stats AS ws WITH(NOLOCK)
WHERE ws.[waiting_tasks_count] > 0
  AND ws.[wait_time_ms] > 100
  AND ws.[wait_type] NOT IN (
    'AZURE_IMDS_VERSIONS', 'BROKER_EVENTHANDLER', 'BROKER_RECEIVE_WAITFOR',
    'BROKER_TASK_STOP', 'BROKER_TO_FLUSH', 'BROKER_TRANSMITTER', 'CHECKPOINT_QUEUE',
    'CHKPT', 'CLR_AUTO_EVENT', 'CLR_MANUAL_EVENT', 'CLR_SEMAPHORE',
    'DBMIRROR_DBM_EVENT', 'DBMIRROR_EVENTS_QUEUE', 'DBMIRROR_WORKER_QUEUE',
    'DBMIRRORING_CMD', 'DIRTY_PAGE_POLL', 'DISPATCHER_QUEUE_SEMAPHORE',
    'EXECSYNC', 'FSAGENT', 'FT_IFTS_SCHEDULER_IDLE_WAIT',
    'FT_IFTSHC_MUTEX', 'HADR_CLUSAPI_CALL', 'HADR_FILESTREAM_IOMGR_IOCOMPLETION',
    'HADR_LOGCAPTURE_WAIT', 'HADR_NOTIFICATION_DEQUEUE', 'HADR_TIMER_TASK',
    'HADR_WORK_QUEUE', 'KSOURCE_WAKEUP', 'LAZYWRITER_SLEEP',
    'LOGMGR_QUEUE', 'MEMORY_ALLOCATION_EXT', 'ONDEMAND_TASK_QUEUE',
    'PREEMPTIVE_OS_AUTHENTICATIONOPS', 'PREEMPTIVE_OS_GETPROCADDRESS',
    'PREEMPTIVE_XE_CALLBACKEXECUTE', 'PREEMPTIVE_XE_DISPATCHER',
    'PREEMPTIVE_XE_GETTARGETSTATE', 'PREEMPTIVE_XE_SESSIONCOMMIT',
    'PREEMPTIVE_XE_TARGETFINALIZE', 'PREEMPTIVE_XE_TARGETINIT',
    'PWAIT_ALL_COMPONENTS_INITIALIZED', 'PWAIT_DIRECTLOGCONSUMER_GETNEXT',
    'PWAIT_EXTENSIBILITY_CLEANUP_TASK',
    'QDS_ASYNC_QUEUE', 'QDS_CLEANUP_STALE_QUERIES_TASK_MAIN_LOOP_SLEEP',
    'QDS_PERSIST_TASK_MAIN_LOOP_SLEEP', 'QDS_SHUTDOWN_QUEUE',
    'REDO_THREAD_PENDING_WORK', 'REQUEST_FOR_DEADLOCK_SEARCH',
    'RESOURCE_QUEUE', 'SERVER_IDLE_CHECK', 'SLEEP_BPOOL_FLUSH',
    'SLEEP_DBSTARTUP', 'SLEEP_DCOMSTARTUP', 'SLEEP_MASTERDBREADY',
    'SLEEP_MASTERMDREADY', 'SLEEP_MASTERUPGRADED', 'SLEEP_MSDBSTARTUP',
    'SLEEP_SYSTEMTASK', 'SLEEP_TASK', 'SLEEP_TEMPDBSTARTUP',
    'SNI_HTTP_ACCEPT', 'SOS_WORK_DISPATCHER', 'SP_SERVER_DIAGNOSTICS_SLEEP',
    'SQLTRACE_BUFFER_FLUSH', 'SQLTRACE_INCREMENTAL_FLUSH_SLEEP',
    'SQLTRACE_WAIT_ENTRIES', 'STARTUP_DEPENDENCY_MANAGER', 'UCS_SESSION_REGISTRATION',
    'WAIT_FOR_RESULTS', 'WAIT_XTP_CKPT_CLOSE', 'WAIT_XTP_HOST_WAIT',
    'WAIT_XTP_OFFLINE_CKPT_NEW_LOG', 'WAIT_XTP_RECOVERY',
    'WAITFOR', 'WAITFOR_TASKSHUTDOWN', 'XE_BUFFERMGR_ALLPROCESSED_EVENT',
    'XE_DISPATCHER_JOIN', 'XE_DISPATCHER_WAIT', 'XE_LIVE_TARGET_TVF',
    'XE_TIMER_EVENT'
  )
ORDER BY ws.[wait_time_ms] DESC;
`

// Match the name under SQL Server's collation, the database incarnation and the last
// creation or rename (backupset drops fractions of a second). A backup can finish
// earlier on the local clock than creation when the clock goes back.
//
// READPAST skips catalog rows locked during CREATE DATABASE. LOOP makes SQL Server
// check that a database is open before reading its recovery status, which would
// otherwise start closed AUTO_CLOSE databases. Replicas and mirrors have incomplete
// histories. Standby copies and snapshots cannot be backed up. HASH keeps the
// history scan independent of the database count on SQL Server 2017. HASH GROUP
// halved full-read CPU on SQL Server 2022 with 300,000 backup rows.
//
// NOWAIT lets us retry a locked history next poll. Reading uncommitted changes
// could advance the cursor past backups hidden by a cleanup that rolls back.
const queryBackups = `
SELECT
  d.database_id, d.name, r.database_guid, d.create_date,
  CASE WHEN d.recovery_model = 3 THEN 0 ELSE 1 END AS has_log_backups,
  GETDATE() AS local_time, GETUTCDATE() AS utc_time,
  s.last_id, b.full_utc, b.differential_utc, b.log_utc
FROM sys.databases AS d WITH (READPAST)
INNER LOOP JOIN sys.database_recovery_status AS r WITH (READPAST)
  ON r.database_id = d.database_id
LEFT JOIN sys.database_mirroring AS m WITH (READPAST) ON m.database_id = d.database_id
CROSS JOIN (
  SELECT COALESCE(MAX(backup_set_id), 0) AS last_id
  FROM msdb.dbo.backupset WITH (NOWAIT)
) AS s
LEFT HASH JOIN (
  SELECT
    h.database_name, h.database_guid, h.database_creation_date,
    MAX(CASE WHEN h.type = 'D' THEN b.finished_utc END) AS full_utc,
    MAX(CASE WHEN h.type = 'I' THEN b.finished_utc END) AS differential_utc,
    MAX(CASE WHEN h.type = 'L' THEN b.finished_utc END) AS log_utc
  FROM msdb.dbo.backupset AS h WITH (NOWAIT)
  CROSS APPLY (VALUES (DATEADD(
    minute,
    CASE
      WHEN h.time_zone BETWEEN -48 AND 56 THEN -15 * h.time_zone
      ELSE -DATEPART(tzoffset, SYSDATETIMEOFFSET())
    END,
    h.backup_finish_date
  ))) AS b(finished_utc)
  WHERE h.backup_set_id > @after
    AND h.type IN ('D', 'I', 'L')
    AND h.backup_finish_date IS NOT NULL
    AND (
      h.server_name = CONVERT(nvarchar(128), SERVERPROPERTY('ServerName'))
      OR NOT EXISTS (
        SELECT 1 FROM msdb.dbo.restorehistory AS r WITH (NOWAIT) WHERE r.backup_set_id = h.backup_set_id
      )
    )
  GROUP BY h.database_guid, h.database_creation_date, h.database_name
) AS b ON b.database_name = d.name
  AND b.database_guid = r.database_guid
  AND b.database_creation_date = DATEADD(millisecond, -DATEPART(millisecond, d.create_date), d.create_date)
WHERE d.database_id > 4
  AND d.state = 0 -- online
  AND d.collation_name IS NOT NULL -- open
  AND r.database_guid IS NOT NULL
  AND d.is_in_standby = 0
  AND d.source_database_id IS NULL
  AND d.replica_id IS NULL
  AND m.mirroring_guid IS NULL
OPTION (HASH GROUP);
`

// A refused read would leave an error in SQL Server every cycle. Check all referenced columns, including
// joins and filters, because SQL Server can grant or deny access per column. Build the two queries once
// from the fixed identifiers below. A missing database, table or column can give NULL.
func canSelectColumns(table string, columns ...string) string {
	checks := make([]string, len(columns))
	for i, column := range columns {
		checks[i] = "HAS_PERMS_BY_NAME(N'" + table + "', N'OBJECT', N'SELECT', N'" + column + "', N'COLUMN')"
	}
	return "ISNULL(" + strings.Join(checks, " & ") + ", 0)"
}

var queryJobAccess = `
SELECT
  ` + canSelectColumns("msdb.dbo.sysjobs", "job_id", "name", "enabled") + ` AS jobs,
  ` + canSelectColumns("msdb.dbo.sysjobhistory",
	"job_id", "instance_id", "run_status", "run_date", "run_time", "run_duration", "step_id") + ` AS history,
  ` + canSelectColumns("msdb.dbo.sysjobactivity",
	"job_id", "session_id", "start_execution_date", "stop_execution_date") + ` AS activity;
`

var queryReplicationAccess = `
SELECT
  ` + canSelectColumns("distribution.dbo.MSreplication_monitordata",
	"publisher_db", "publication", "status", "warning", "worst_latency", "best_latency", "avg_latency",
	"isagentrunningnow") + ` AS publications,
  ` + canSelectColumns("distribution.dbo.MSpublications", "publication_id", "publisher_db", "publication") + `
  & ` + canSelectColumns("distribution.dbo.MSsubscriptions", "publication_id", "subscription_type") + ` AS subscriptions;
`

const queryJobs = `
SELECT
  CONVERT(varchar(36), job_id) AS job_id,
  name,
  enabled
FROM msdb.dbo.sysjobs
ORDER BY name, job_id;
`

// The history queries return the latest finished execution of each job and whether one of its
// steps failed. They avoid functions that need SQL Server 2012 or later.
const queryJobLastExecutionsHead = `
WITH final_summary_rows AS (
  SELECT
    sh.job_id,
    sh.instance_id,
    sh.run_status,
    sh.run_date,
    sh.run_time,
    sh.run_duration,
    ROW_NUMBER() OVER (
      PARTITION BY sh.job_id
      ORDER BY sh.instance_id DESC
    ) AS row_num
  FROM msdb.dbo.sysjobhistory AS sh
  JOIN msdb.dbo.sysjobs AS j
    ON j.job_id = sh.job_id
  WHERE sh.step_id = 0
    AND sh.run_status IN (0, 1, 3)
`

const queryJobLastExecutionsTail = `
),
latest_final_summary AS (
  SELECT
    fs.job_id,
    fs.instance_id,
    (
      SELECT MAX(prev.instance_id)
      FROM final_summary_rows AS prev
      WHERE prev.job_id = fs.job_id
        AND prev.instance_id < fs.instance_id
    ) AS previous_summary_instance_id,
    fs.run_status,
    ((CAST(fs.run_duration AS bigint) / 10000) * 3600)
      + (((CAST(fs.run_duration AS bigint) % 10000) / 100) * 60)
      + (CAST(fs.run_duration AS bigint) % 100) AS duration_seconds,
    DATEADD(
      second,
      ((fs.run_time / 10000) * 3600)
        + (((fs.run_time % 10000) / 100) * 60)
        + (fs.run_time % 100),
      CONVERT(
        datetime,
        CASE
          WHEN ISDATE(CONVERT(char(8), NULLIF(fs.run_date, 0))) = 1
            THEN CONVERT(char(8), fs.run_date)
          ELSE NULL
        END,
        112
      )
    ) AS started_at
  FROM final_summary_rows AS fs
  WHERE row_num = 1
),
failed_steps AS (
  SELECT
    ls.job_id,
    COUNT_BIG(*) AS failed_step_count
  FROM latest_final_summary AS ls
  JOIN msdb.dbo.sysjobhistory AS sh
    ON sh.job_id = ls.job_id
   AND sh.step_id > 0
   AND sh.run_status = 0
   AND sh.instance_id < ls.instance_id
   AND (
        ls.previous_summary_instance_id IS NULL
        OR sh.instance_id > ls.previous_summary_instance_id
   )
  GROUP BY ls.job_id
)
SELECT
  CONVERT(varchar(36), ls.job_id) AS job_id,
  ls.run_status,
  ls.duration_seconds,
  CASE
    WHEN ls.started_at IS NULL THEN NULL
    WHEN DATEDIFF(
      second,
      DATEADD(second, CAST(ls.duration_seconds AS int), ls.started_at),
      GETDATE()
    ) < 0 THEN 0
    ELSE DATEDIFF(
      second,
      DATEADD(second, CAST(ls.duration_seconds AS int), ls.started_at),
      GETDATE()
    )
  END AS age_seconds,
  CASE WHEN COALESCE(fs.failed_step_count, 0) > 0 THEN 1 ELSE 0 END AS has_failed_step
FROM latest_final_summary AS ls
LEFT JOIN failed_steps AS fs
  ON fs.job_id = ls.job_id;
`

// queryJobLastExecutions covers enabled jobs, queryJobLastExecutionsAll every job.
const queryJobLastExecutions = queryJobLastExecutionsHead + `  AND j.enabled = 1
` + queryJobLastExecutionsTail

const queryJobLastExecutionsAll = queryJobLastExecutionsHead + queryJobLastExecutionsTail

// The activity queries return the runtime of each job in the latest SQL Server Agent session,
// zero when the job is not running. queryJobCurrentExecutions covers enabled jobs,
// queryJobCurrentExecutionsAll every job.
const queryJobCurrentExecutionsAll = `
WITH latest_session AS (
  SELECT MAX(session_id) AS session_id
  FROM msdb.dbo.sysjobactivity
)
SELECT
  CONVERT(varchar(36), ja.job_id) AS job_id,
  CASE
    WHEN ja.start_execution_date IS NOT NULL
     AND ja.stop_execution_date IS NULL
     AND DATEDIFF(second, ja.start_execution_date, GETDATE()) > 0
      THEN DATEDIFF(second, ja.start_execution_date, GETDATE())
    ELSE 0
  END AS current_execution_time_seconds
FROM msdb.dbo.sysjobactivity AS ja
JOIN msdb.dbo.sysjobs AS j
  ON j.job_id = ja.job_id
WHERE ja.session_id = (SELECT session_id FROM latest_session)
`

const queryJobCurrentExecutions = queryJobCurrentExecutionsAll + `  AND j.enabled = 1
`

// queryReplicationStatus aggregates the agents of a publication and leaves out the 'ALL' placeholder.
const queryReplicationStatus = `
SELECT
  publisher_db,
  publication,
  MAX(status) AS status,
  MAX(warning) AS warning,
  MAX(ISNULL(worst_latency, 0)) AS worst_latency,
  MIN(CASE WHEN best_latency IS NULL OR best_latency = 0 THEN 999999 ELSE best_latency END) AS best_latency,
  AVG(ISNULL(avg_latency, 0)) AS avg_latency,
  SUM(CASE WHEN isagentrunningnow = 1 THEN 1 ELSE 0 END) AS running_agents
FROM distribution.dbo.MSreplication_monitordata
WHERE publication != 'ALL'
GROUP BY publisher_db, publication;
`

const querySubscriptionCount = `
SELECT
  p.publisher_db,
  p.publication,
  COUNT(s.subscription_type) AS subscription_count
FROM distribution.dbo.MSpublications p
LEFT JOIN distribution.dbo.MSsubscriptions s
  ON p.publication_id = s.publication_id
GROUP BY p.publisher_db, p.publication;
`

const queryHadrEnabled = `
SELECT CAST(SERVERPROPERTY('IsHadrEnabled') AS int);
`

// ISNULL returns the type of its first argument. The states are tinyint, which cannot hold -1, so they
// become int first. Otherwise SQL Server rejects the whole query.
const queryAGHealth = `
SELECT
  ag.name AS ag_name,
  ISNULL(CAST(ags.synchronization_health AS int), -1) AS synchronization_health,
  ISNULL(CAST(ags.primary_recovery_health AS int), -1) AS primary_recovery_health,
  ISNULL(CAST(ags.secondary_recovery_health AS int), -1) AS secondary_recovery_health
FROM sys.availability_groups AS ag
INNER JOIN sys.dm_hadr_availability_group_states AS ags
  ON ag.group_id = ags.group_id;
`

const queryAGReplicas = `
SELECT
  ag.name AS ag_name,
  ar.replica_server_name,
  LOWER(ar.availability_mode_desc) AS availability_mode,
  LOWER(ar.failover_mode_desc) AS failover_mode,
  ISNULL(CAST(ars.role AS int), -1) AS role,
  ISNULL(CAST(ars.connected_state AS int), -1) AS connected_state,
  ISNULL(CAST(ars.synchronization_health AS int), -1) AS synchronization_health
FROM sys.availability_replicas AS ar
INNER JOIN sys.availability_groups AS ag
  ON ar.group_id = ag.group_id
INNER JOIN sys.dm_hadr_availability_replica_states AS ars
  ON ar.replica_id = ars.replica_id;
`

// queryAGDatabasesPre2016 is queryAGDatabases2016 without secondary_lag_seconds, which
// SQL Server 2016 added.
const queryAGDatabasesPre2016 = `
SELECT
  ag.name AS ag_name,
  ar.replica_server_name,
  DB_NAME(drs.database_id) AS database_name,
  ISNULL(CAST(drs.synchronization_state AS int), -1) AS synchronization_state,
  ISNULL(CAST(drs.is_suspended AS int), -1) AS is_suspended,
  drs.log_send_queue_size * 1024 AS log_send_queue_size,
  drs.log_send_rate * 1024 AS log_send_rate,
  drs.redo_queue_size * 1024 AS redo_queue_size,
  drs.redo_rate * 1024 AS redo_rate,
  drs.filestream_send_rate * 1024 AS filestream_send_rate,
  NULL AS secondary_lag_seconds
FROM sys.dm_hadr_database_replica_states AS drs
INNER JOIN sys.availability_replicas AS ar
  ON drs.replica_id = ar.replica_id
INNER JOIN sys.availability_groups AS ag
  ON drs.group_id = ag.group_id;
`

const queryAGDatabases2016 = `
SELECT
  ag.name AS ag_name,
  ar.replica_server_name,
  DB_NAME(drs.database_id) AS database_name,
  ISNULL(CAST(drs.synchronization_state AS int), -1) AS synchronization_state,
  ISNULL(CAST(drs.is_suspended AS int), -1) AS is_suspended,
  drs.log_send_queue_size * 1024 AS log_send_queue_size,
  drs.log_send_rate * 1024 AS log_send_rate,
  drs.redo_queue_size * 1024 AS redo_queue_size,
  drs.redo_rate * 1024 AS redo_rate,
  drs.filestream_send_rate * 1024 AS filestream_send_rate,
  drs.secondary_lag_seconds
FROM sys.dm_hadr_database_replica_states AS drs
INNER JOIN sys.availability_replicas AS ar
  ON drs.replica_id = ar.replica_id
INNER JOIN sys.availability_groups AS ag
  ON drs.group_id = ag.group_id;
`

const queryAGCluster = `
SELECT
  quorum_state
FROM sys.dm_hadr_cluster;
`

const queryAGClusterMembers = `
SELECT
  member_name,
  member_state,
  number_of_quorum_votes
FROM sys.dm_hadr_cluster_members;
`

const queryAGFailoverReadiness = `
SELECT
  ag.name AS ag_name,
  ar.replica_server_name,
  dcs.database_name,
  CAST(ISNULL(dcs.is_failover_ready, 0) AS int) AS is_failover_ready,
  CAST(ISNULL(dcs.is_database_joined, 0) AS int) AS is_database_joined
FROM sys.dm_hadr_database_replica_cluster_states AS dcs
INNER JOIN sys.availability_replicas AS ar
  ON dcs.replica_id = ar.replica_id
INNER JOIN sys.availability_groups AS ag
  ON ar.group_id = ag.group_id;
`

const queryAGPageRepair = `
SELECT
  DB_NAME(database_id) AS database_name,
  SUM(CASE WHEN page_status = 4 THEN 1 ELSE 0 END) AS successful_repairs,
  SUM(CASE WHEN page_status = 5 THEN 1 ELSE 0 END) AS failed_repairs
FROM sys.dm_hadr_auto_page_repair
GROUP BY database_id;
`

// queryAGThreads needs SQL Server 2019 or later.
const queryAGThreads = `
SELECT
  name AS ag_name,
  num_capture_threads,
  num_redo_threads,
  num_parallel_redo_threads
FROM sys.dm_hadr_ag_threads;
`
