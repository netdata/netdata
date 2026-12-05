// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"fmt"
	"strconv"
)

func (c *Collector) collectServerMetrics() error {
	if err := c.collectConnectionsUsed(); err != nil {
		return fmt.Errorf("querying server connections used error: %v", err)
	}
	if err := c.collectConnectionsState(); err != nil {
		return fmt.Errorf("querying server connections state error: %v", err)
	}
	if err := c.collectCheckpoints(); err != nil {
		return fmt.Errorf("querying database conflicts error: %v", err)
	}
	if err := c.collectUptime(); err != nil {
		return fmt.Errorf("querying server uptime error: %v", err)
	}
	if err := c.collectTXIDWraparound(); err != nil {
		return fmt.Errorf("querying txid wraparound error: %v", err)
	}
	if err := c.collectWALWrites(); err != nil {
		return fmt.Errorf("querying wal writes error: %v", err)
	}
	if err := c.collectCatalogRelations(); err != nil {
		return fmt.Errorf("querying catalog relations error: %v", err)
	}
	if c.server.version >= pgVersion94 {
		if err := c.collectAutovacuumWorkers(); err != nil {
			return fmt.Errorf("querying autovacuum workers error: %v", err)
		}
	}
	if c.server.version >= pgVersion10 {
		if err := c.collectXactQueryRunningTime(); err != nil {
			return fmt.Errorf("querying xact/query running time: %v", err)
		}
		if err := c.collectActiveSessions(); err != nil {
			return fmt.Errorf("querying active sessions: %v", err)
		}
	}

	if !c.isSuperUser() {
		return nil
	}

	if c.server.version >= pgVersion94 {
		if err := c.collectWALFiles(); err != nil {
			return fmt.Errorf("querying wal files error: %v", err)
		}
	}
	if err := c.collectWALArchiveFiles(); err != nil {
		return fmt.Errorf("querying wal archive files error: %v", err)
	}

	return nil
}

func (c *Collector) collectConnectionsUsed() error {
	q := queryServerCurrentConnectionsUsed()

	var v string
	if err := c.queryRow(q, &v); err != nil {
		return err
	}

	c.mx.connUsed = parseInt(v)

	return nil
}

func (c *Collector) collectConnectionsState() error {
	q := queryServerConnectionsState()

	var state string
	return c.queryRows(q, func(column, value string, rowEnd bool) {
		switch column {
		case "state":
			state = value
		case "count":
			switch state {
			case "active":
				c.mx.connStateActive = parseInt(value)
			case "idle":
				c.mx.connStateIdle = parseInt(value)
			case "idle in transaction":
				c.mx.connStateIdleInTrans = parseInt(value)
			case "idle in transaction (aborted)":
				c.mx.connStateIdleInTransAborted = parseInt(value)
			case "fastpath function call":
				c.mx.connStateFastpathFunctionCall = parseInt(value)
			case "disabled":
				c.mx.connStateDisabled = parseInt(value)
			}
		}
	})
}

func (c *Collector) collectCheckpoints() error {
	q := queryCheckpoints(c.server.version)

	return c.queryRows(q, func(column, value string, _ bool) {
		switch column {
		case "checkpoints_timed":
			c.mx.checkpointsTimed = parseInt(value)
		case "checkpoints_req":
			c.mx.checkpointsReq = parseInt(value)
		case "checkpoint_write_time":
			c.mx.checkpointWriteTime = parseInt(value)
		case "checkpoint_sync_time":
			c.mx.checkpointSyncTime = parseInt(value)
		case "buffers_checkpoint_bytes":
			c.mx.buffersCheckpoint = parseInt(value)
		case "buffers_clean_bytes":
			c.mx.buffersClean = parseInt(value)
		case "maxwritten_clean":
			c.mx.maxwrittenClean = parseInt(value)
		case "buffers_backend_bytes":
			c.mx.buffersBackend = parseInt(value)
		case "buffers_backend_fsync":
			c.mx.buffersBackendFsync = parseInt(value)
		case "buffers_alloc_bytes":
			c.mx.buffersAlloc = parseInt(value)
		}
	})
}

func (c *Collector) collectUptime() error {
	q := queryServerUptime()

	var s string
	if err := c.queryRow(q, &s); err != nil {
		return err
	}

	c.mx.uptime = parseFloatTruncated(s)

	return nil
}

func (c *Collector) collectTXIDWraparound() error {
	q := queryTXIDWraparound()

	return c.queryRows(q, func(column, value string, _ bool) {
		switch column {
		case "oldest_current_xid":
			c.mx.oldestXID = parseInt(value)
		case "percent_towards_wraparound":
			c.mx.percentTowardsWraparound = parseInt(value)
		case "percent_towards_emergency_autovacuum":
			c.mx.percentTowardsEmergencyAutovacuum = parseInt(value)
		}
	})
}

func (c *Collector) collectWALWrites() error {
	q := queryWALWrites(c.server.version)

	var v int64
	if err := c.queryRow(q, &v); err != nil {
		return err
	}

	c.mx.walWrites = v

	return nil
}

func (c *Collector) collectWALFiles() error {
	q := queryWALFiles(c.server.version)

	return c.queryRows(q, func(column, value string, _ bool) {
		switch column {
		case "wal_recycled_files":
			c.mx.walRecycledFiles = parseInt(value)
		case "wal_written_files":
			c.mx.walWrittenFiles = parseInt(value)
		}
	})
}

func (c *Collector) collectWALArchiveFiles() error {
	q := queryWALArchiveFiles(c.server.version)

	return c.queryRows(q, func(column, value string, _ bool) {
		switch column {
		case "wal_archive_files_ready_count":
			c.mx.walArchiveFilesReady = parseInt(value)
		case "wal_archive_files_done_count":
			c.mx.walArchiveFilesDone = parseInt(value)
		}
	})
}

func (c *Collector) collectCatalogRelations() error {
	q := queryCatalogRelations()

	var kind string
	var count, size int64
	return c.queryRows(q, func(column, value string, rowEnd bool) {
		switch column {
		case "relkind":
			kind = value
		case "count":
			count = parseInt(value)
		case "size":
			size = parseInt(value)
		}
		if !rowEnd {
			return
		}
		// https://www.postgresql.org/docs/current/catalog-pg-class.html
		switch kind {
		case "r":
			c.mx.relkindOrdinaryTable = count
			c.mx.relkindOrdinaryTableSize = size
		case "i":
			c.mx.relkindIndex = count
			c.mx.relkindIndexSize = size
		case "S":
			c.mx.relkindSequence = count
			c.mx.relkindSequenceSize = size
		case "t":
			c.mx.relkindTOASTTable = count
			c.mx.relkindTOASTTableSize = size
		case "v":
			c.mx.relkindView = count
			c.mx.relkindViewSize = size
		case "m":
			c.mx.relkindMatView = count
			c.mx.relkindMatViewSize = size
		case "c":
			c.mx.relkindCompositeType = count
			c.mx.relkindCompositeTypeSize = size
		case "f":
			c.mx.relkindForeignTable = count
			c.mx.relkindForeignTableSize = size
		case "p":
			c.mx.relkindPartitionedTable = count
			c.mx.relkindPartitionedTableSize = size
		case "I":
			c.mx.relkindPartitionedIndex = count
			c.mx.relkindPartitionedIndexSize = size
		}
	})
}

func (c *Collector) collectAutovacuumWorkers() error {
	q := queryAutovacuumWorkers()

	return c.queryRows(q, func(column, value string, _ bool) {
		switch column {
		case "autovacuum_analyze":
			c.mx.autovacuumWorkersAnalyze = parseInt(value)
		case "autovacuum_vacuum_analyze":
			c.mx.autovacuumWorkersVacuumAnalyze = parseInt(value)
		case "autovacuum_vacuum":
			c.mx.autovacuumWorkersVacuum = parseInt(value)
		case "autovacuum_vacuum_freeze":
			c.mx.autovacuumWorkersVacuumFreeze = parseInt(value)
		case "autovacuum_brin_summarize":
			c.mx.autovacuumWorkersBrinSummarize = parseInt(value)
		}
	})
}

// collectActiveSessions counts active sessions per wait class for the server and for each database. Rows of databases
// without database metrics (template databases) count only for the server: deriveMetrics drops their entries.
func (c *Collector) collectActiveSessions() error {
	q := queryActiveSessions()

	var dbname, waitType string
	return c.queryRows(q, func(column, value string, rowEnd bool) {
		switch column {
		case "datname":
			dbname = value
		case "wait_event_type":
			waitType = value
		case "sessions":
			n := parseInt(value)
			class := waitClassOf(waitType)
			c.mx.activeSessions[class] += n
			if dbname != "" {
				c.getDBMetrics(dbname).activeSessions[class] += n
			}
		}
	})
}

func (c *Collector) collectXactQueryRunningTime() error {
	c.mx.xactTimeHist.resetSample()
	c.mx.queryTimeHist.resetSample()
	q := queryXactQueryRunningTime()

	var state string
	return c.queryRows(q, func(column, value string, _ bool) {
		switch column {
		case "state":
			state = value
		case "xact_running_time":
			v, _ := strconv.ParseFloat(value, 64)
			c.mx.xactTimeHist.observe(v)
		case "query_running_time":
			if state == "active" {
				v, _ := strconv.ParseFloat(value, 64)
				c.mx.queryTimeHist.observe(v)
			}
		}
	})
}

// TODO: this is not correct and we should use pg_stat_activity.
// But we need to check what connections (backend_type) count towards 'max_connections'.
// I think python version query doesn't count it correctly.
// https://github.com/netdata/netdata/blob/1782e2d002bc5203128e5a5d2b801010e2822d2d/collectors/python.d.plugin/postgres/postgres.chart.py#L266
func queryServerCurrentConnectionsUsed() string {
	return "SELECT sum(numbackends) FROM pg_stat_database;"
}

func queryServerConnectionsState() string {
	return `
SELECT state,
       COUNT(*)
FROM pg_stat_activity
WHERE state IN
      (
       'active',
       'idle',
       'idle in transaction',
       'idle in transaction (aborted)',
       'fastpath function call',
       'disabled'
          )
GROUP BY state;
`
}

// queryActiveSessions counts the client backends and parallel workers that are running a statement, per database and
// wait event type (NULL: not waiting). Other backends are left out: an idle walsender stays 'active' while it waits
// for WAL. The collector's own session is excluded. backend_type exists since PostgreSQL 10.
func queryActiveSessions() string {
	return `
SELECT datname,
       wait_event_type,
       count(*) AS sessions
FROM pg_stat_activity
WHERE state = 'active'
  AND backend_type IN ('client backend', 'parallel worker')
  AND pid <> pg_backend_pid()
GROUP BY datname,
         wait_event_type;
`
}

func queryCheckpoints(version int) string {
	// definition by version: https://pgpedia.info/p/pg_stat_bgwriter.html
	// docs: https://www.postgresql.org/docs/current/monitoring-stats.html#MONITORING-PG-STAT-BGWRITER-VIEW
	// code: https://github.com/postgres/postgres/blob/366283961ac0ed6d89014444c6090f3fd02fce0a/src/backend/catalog/system_views.sql#L1104

	if version < pgVersion17 {

		return `
SELECT checkpoints_timed,
       checkpoints_req,
       checkpoint_write_time,
       checkpoint_sync_time,
       buffers_checkpoint * current_setting('block_size')::numeric AS buffers_checkpoint_bytes,
       buffers_clean * current_setting('block_size')::numeric      AS buffers_clean_bytes,
       maxwritten_clean,
       buffers_backend * current_setting('block_size')::numeric    AS buffers_backend_bytes,
       buffers_backend_fsync,
       buffers_alloc * current_setting('block_size')::numeric      AS buffers_alloc_bytes
FROM pg_stat_bgwriter;
`
	}
	return `
SELECT 
    chkpt.num_timed AS checkpoints_timed,
    chkpt.num_requested AS checkpoints_req,
    chkpt.write_time AS checkpoint_write_time,
    chkpt.sync_time AS checkpoint_sync_time,
    chkpt.buffers_written * current_setting('block_size')::numeric AS buffers_checkpoint_bytes,
    bgwrtr.buffers_clean * current_setting('block_size')::numeric  AS buffers_clean_bytes,
    bgwrtr.maxwritten_clean,
    bgwrtr.buffers_alloc * current_setting('block_size')::numeric  AS buffers_alloc_bytes
FROM 
    pg_stat_bgwriter AS bgwrtr,
    pg_stat_checkpointer AS chkpt;
`
}

func queryServerUptime() string {
	return `SELECT EXTRACT(epoch FROM CURRENT_TIMESTAMP - pg_postmaster_start_time());`
}

func queryTXIDWraparound() string {
	// https://www.crunchydata.com/blog/managing-transaction-id-wraparound-in-postgresql
	return `
    WITH max_age AS ( SELECT
        2000000000 as max_old_xid,
        setting AS autovacuum_freeze_max_age 
    FROM
        pg_catalog.pg_settings 
    WHERE
        name = 'autovacuum_freeze_max_age'), per_database_stats AS ( SELECT
        datname ,
        m.max_old_xid::int ,
        m.autovacuum_freeze_max_age::int ,
        age(d.datfrozenxid) AS oldest_current_xid 
    FROM
        pg_catalog.pg_database d 
    JOIN
        max_age m 
            ON (true) 
    WHERE
        d.datallowconn) SELECT
        max(oldest_current_xid) AS oldest_current_xid ,
        max(ROUND(100*(oldest_current_xid/max_old_xid::float))) AS percent_towards_wraparound ,
        max(ROUND(100*(oldest_current_xid/autovacuum_freeze_max_age::float))) AS percent_towards_emergency_autovacuum 
    FROM
        per_database_stats;
`
}

func queryWALWrites(version int) string {
	if version < pgVersion10 {
		return `
SELECT
    pg_xlog_location_diff( 
    CASE
        pg_is_in_recovery() 
        WHEN
            TRUE 
        THEN
            pg_last_xlog_receive_location() 
        ELSE
            pg_current_xlog_location() 
    END
, '0/0') AS wal_writes ;
`
	}
	return `
SELECT
    pg_wal_lsn_diff( 
    CASE
        pg_is_in_recovery() 
        WHEN
            TRUE 
        THEN
            pg_last_wal_receive_lsn() 
        ELSE
            pg_current_wal_lsn() 
    END
, '0/0') AS wal_writes ;
`
}

func queryWALFiles(version int) string {
	if version < pgVersion10 {
		return `
SELECT count(*) FILTER (WHERE type = 'recycled') AS wal_recycled_files,
       count(*) FILTER (WHERE type = 'written')  AS wal_written_files
FROM (SELECT wal.name,
             pg_xlogfile_name(
                     CASE pg_is_in_recovery()
                         WHEN true THEN NULL
                         ELSE pg_current_xlog_location()
                         END),
             CASE
                 WHEN wal.name > pg_xlogfile_name(
                         CASE pg_is_in_recovery()
                             WHEN true THEN NULL
                             ELSE pg_current_xlog_location()
                             END) THEN 'recycled'
                 ELSE 'written'
                 END AS type
      FROM pg_catalog.pg_ls_dir('pg_xlog') AS wal(name)
      WHERE name ~ '^[0-9A-F]{24}$'
      ORDER BY (pg_stat_file('pg_xlog/' || name, true)).modification,
               wal.name DESC) sub;
`
	}
	return `
SELECT count(*) FILTER (WHERE type = 'recycled') AS wal_recycled_files,
       count(*) FILTER (WHERE type = 'written')  AS wal_written_files
FROM (SELECT wal.name,
             pg_walfile_name(
                     CASE pg_is_in_recovery()
                         WHEN true THEN NULL
                         ELSE pg_current_wal_lsn()
                         END),
             CASE
                 WHEN wal.name > pg_walfile_name(
                         CASE pg_is_in_recovery()
                             WHEN true THEN NULL
                             ELSE pg_current_wal_lsn()
                             END) THEN 'recycled'
                 ELSE 'written'
                 END AS type
      FROM pg_catalog.pg_ls_dir('pg_wal') AS wal(name)
      WHERE name ~ '^[0-9A-F]{24}$'
      ORDER BY (pg_stat_file('pg_wal/' || name, true)).modification,
               wal.name DESC) sub;
`
}

func queryWALArchiveFiles(version int) string {
	if version < pgVersion10 {
		return `
    SELECT
        CAST(COALESCE(SUM(CAST(archive_file ~ $r$\.ready$$r$ as INT)),
        0) AS INT) AS wal_archive_files_ready_count,
        CAST(COALESCE(SUM(CAST(archive_file ~ $r$\.done$$r$ AS INT)),
        0) AS INT)  AS wal_archive_files_done_count 
    FROM
        pg_catalog.pg_ls_dir('pg_xlog/archive_status') AS archive_files (archive_file);
`
	}
	return `
    SELECT
        CAST(COALESCE(SUM(CAST(archive_file ~ $r$\.ready$$r$ as INT)),
        0) AS INT) AS wal_archive_files_ready_count,
        CAST(COALESCE(SUM(CAST(archive_file ~ $r$\.done$$r$ AS INT)),
        0) AS INT)  AS wal_archive_files_done_count 
    FROM
        pg_catalog.pg_ls_dir('pg_wal/archive_status') AS archive_files (archive_file);
`
}

func queryCatalogRelations() string {
	// kind of same as
	// https://github.com/netdata/netdata/blob/750810e1798e09cc6210e83594eb9ed4905f8f12/collectors/python.d.plugin/postgres/postgres.chart.py#L336-L354
	// TODO: do we need that? It is optional and disabled by default in py version.
	return `
SELECT relkind,
       COUNT(1),
       SUM(relpages) * current_setting('block_size')::NUMERIC AS size
FROM pg_class
GROUP BY relkind;
`
}

func queryAutovacuumWorkers() string {
	// https://github.com/postgres/postgres/blob/9e4f914b5eba3f49ab99bdecdc4f96fac099571f/src/backend/postmaster/autovacuum.c#L3168-L3183
	return `
SELECT count(*) FILTER (
    WHERE
            query LIKE 'autovacuum: ANALYZE%%'
        AND query NOT LIKE '%%to prevent wraparound%%'
    )        AS autovacuum_analyze,
       count(*) FILTER (
           WHERE
                   query LIKE 'autovacuum: VACUUM ANALYZE%%'
               AND query NOT LIKE '%%to prevent wraparound%%'
           ) AS autovacuum_vacuum_analyze,
       count(*) FILTER (
           WHERE
                   query LIKE 'autovacuum: VACUUM %.%%'
               AND query NOT LIKE '%%to prevent wraparound%%'
           ) AS autovacuum_vacuum,
       count(*) FILTER (
           WHERE
           query LIKE '%%to prevent wraparound%%'
           ) AS autovacuum_vacuum_freeze,
       count(*) FILTER (
           WHERE
           query LIKE 'autovacuum: BRIN summarize%%'
           ) AS autovacuum_brin_summarize
FROM pg_stat_activity
WHERE query NOT LIKE '%%pg_stat_activity%%';
`
}

func queryXactQueryRunningTime() string {
	return `
SELECT datname,
       state,
       EXTRACT(epoch from now() - xact_start)  as xact_running_time,
       EXTRACT(epoch from now() - query_start) as query_running_time
FROM pg_stat_activity
WHERE datname IS NOT NULL
  AND state IN
      (
       'active',
       'idle in transaction',
       'idle in transaction (aborted)'
          )
  AND backend_type = 'client backend';
`
}
