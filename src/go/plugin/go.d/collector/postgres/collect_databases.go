// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"fmt"
)

func (c *Collector) collectDatabases() error {
	if err := c.collectDatabaseStats(); err != nil {
		return fmt.Errorf("querying database stats error: %v", err)
	}
	if err := c.collectDatabaseSize(); err != nil {
		return fmt.Errorf("querying database size error: %v", err)
	}
	if c.isInRecovery() {
		if err := c.collectDatabaseConflicts(); err != nil {
			return fmt.Errorf("querying database conflicts error: %v", err)
		}
	}
	if err := c.collectDatabaseLocks(); err != nil {
		return fmt.Errorf("querying database locks error: %v", err)
	}
	return nil
}

func (c *Collector) collectDatabaseStats() error {
	q := queryDatabaseStats()

	var db string
	return c.queryRows(q, func(column, value string, _ bool) {
		switch column {
		case "datname":
			db = value
			c.getDBMetrics(db).updated = true
		case "numbackends":
			c.getDBMetrics(db).numBackends = parseInt(value)
		case "datconnlimit":
			c.getDBMetrics(db).datConnLimit = parseInt(value)
		case "xact_commit":
			c.getDBMetrics(db).xactCommit.last = parseInt(value)
		case "xact_rollback":
			c.getDBMetrics(db).xactRollback.last = parseInt(value)
		case "blks_read_bytes":
			c.getDBMetrics(db).blksRead.last = parseInt(value)
		case "blks_hit_bytes":
			c.getDBMetrics(db).blksHit.last = parseInt(value)
		case "tup_returned":
			c.getDBMetrics(db).tupReturned.last = parseInt(value)
		case "tup_fetched":
			c.getDBMetrics(db).tupFetched.last = parseInt(value)
		case "tup_inserted":
			c.getDBMetrics(db).tupInserted = parseInt(value)
		case "tup_updated":
			c.getDBMetrics(db).tupUpdated = parseInt(value)
		case "tup_deleted":
			c.getDBMetrics(db).tupDeleted = parseInt(value)
		case "conflicts":
			c.getDBMetrics(db).conflicts = parseInt(value)
		case "temp_files":
			c.getDBMetrics(db).tempFiles = parseInt(value)
		case "temp_bytes":
			c.getDBMetrics(db).tempBytes = parseInt(value)
		case "deadlocks":
			c.getDBMetrics(db).deadlocks = parseInt(value)
		}
	})
}

func (c *Collector) collectDatabaseSize() error {
	q := queryDatabaseSize(c.server.version)

	var db string
	return c.queryRows(q, func(column, value string, _ bool) {
		switch column {
		case "datname":
			db = value
		case "size":
			c.getDBMetrics(db).size = new(parseInt(value))
		}
	})
}

func (c *Collector) collectDatabaseConflicts() error {
	q := queryDatabaseConflicts()

	var db string
	return c.queryRows(q, func(column, value string, _ bool) {
		switch column {
		case "datname":
			db = value
			c.getDBMetrics(db).updated = true
		case "confl_tablespace":
			c.getDBMetrics(db).conflTablespace = parseInt(value)
		case "confl_lock":
			c.getDBMetrics(db).conflLock = parseInt(value)
		case "confl_snapshot":
			c.getDBMetrics(db).conflSnapshot = parseInt(value)
		case "confl_bufferpin":
			c.getDBMetrics(db).conflBufferpin = parseInt(value)
		case "confl_deadlock":
			c.getDBMetrics(db).conflDeadlock = parseInt(value)
		}
	})
}

func (c *Collector) collectDatabaseLocks() error {
	q := queryDatabaseLocks()

	var db, mode string
	var granted bool
	return c.queryRows(q, func(column, value string, _ bool) {
		switch column {
		case "datname":
			db = value
			c.getDBMetrics(db).updated = true
		case "mode":
			mode = value
		case "granted":
			granted = value == "true" || value == "t"
		case "locks_count":
			// https://github.com/postgres/postgres/blob/7c34555f8c39eeefcc45b3c3f027d7a063d738fc/src/include/storage/lockdefs.h#L36-L45
			// https://www.postgresql.org/docs/7.2/locking-tables.html
			switch {
			case mode == "AccessShareLock" && granted:
				c.getDBMetrics(db).accessShareLockHeld = parseInt(value)
			case mode == "AccessShareLock":
				c.getDBMetrics(db).accessShareLockAwaited = parseInt(value)
			case mode == "RowShareLock" && granted:
				c.getDBMetrics(db).rowShareLockHeld = parseInt(value)
			case mode == "RowShareLock":
				c.getDBMetrics(db).rowShareLockAwaited = parseInt(value)
			case mode == "RowExclusiveLock" && granted:
				c.getDBMetrics(db).rowExclusiveLockHeld = parseInt(value)
			case mode == "RowExclusiveLock":
				c.getDBMetrics(db).rowExclusiveLockAwaited = parseInt(value)
			case mode == "ShareUpdateExclusiveLock" && granted:
				c.getDBMetrics(db).shareUpdateExclusiveLockHeld = parseInt(value)
			case mode == "ShareUpdateExclusiveLock":
				c.getDBMetrics(db).shareUpdateExclusiveLockAwaited = parseInt(value)
			case mode == "ShareLock" && granted:
				c.getDBMetrics(db).shareLockHeld = parseInt(value)
			case mode == "ShareLock":
				c.getDBMetrics(db).shareLockAwaited = parseInt(value)
			case mode == "ShareRowExclusiveLock" && granted:
				c.getDBMetrics(db).shareRowExclusiveLockHeld = parseInt(value)
			case mode == "ShareRowExclusiveLock":
				c.getDBMetrics(db).shareRowExclusiveLockAwaited = parseInt(value)
			case mode == "ExclusiveLock" && granted:
				c.getDBMetrics(db).exclusiveLockHeld = parseInt(value)
			case mode == "ExclusiveLock":
				c.getDBMetrics(db).exclusiveLockAwaited = parseInt(value)
			case mode == "AccessExclusiveLock" && granted:
				c.getDBMetrics(db).accessExclusiveLockHeld = parseInt(value)
			case mode == "AccessExclusiveLock":
				c.getDBMetrics(db).accessExclusiveLockAwaited = parseInt(value)
			}
		}
	})
}

func (c *Collector) getDBMetrics(name string) *dbMetrics {
	db, ok := c.mx.dbs[name]
	if !ok {
		db = &dbMetrics{name: name}
		c.mx.dbs[name] = db
	}
	return db
}

func queryDatabaseStats() string {
	// definition by version: https://pgpedia.info/p/pg_stat_database.html
	// docs: https://www.postgresql.org/docs/current/monitoring-stats.html#MONITORING-PG-STAT-DATABASE-VIEW
	// code: https://github.com/postgres/postgres/blob/366283961ac0ed6d89014444c6090f3fd02fce0a/src/backend/catalog/system_views.sql#L1018

	return `
SELECT stat.datname,
       numbackends,
       pg_database.datconnlimit,
       xact_commit,
       xact_rollback,
       blks_read * current_setting('block_size')::numeric AS blks_read_bytes,
       blks_hit * current_setting('block_size')::numeric  AS blks_hit_bytes,
       tup_returned,
       tup_fetched,
       tup_inserted,
       tup_updated,
       tup_deleted,
       conflicts,
       temp_files,
       temp_bytes,
       deadlocks
FROM pg_stat_database stat
         INNER JOIN
     pg_database
     ON pg_database.datname = stat.datname
WHERE pg_database.datistemplate = false;
`
}

func queryDatabaseSize(version int) string {
	if version < pgVersion10 {
		return `
SELECT datname,
       pg_database_size(datname) AS size
FROM pg_database
WHERE pg_database.datistemplate = false
  AND has_database_privilege((SELECT CURRENT_USER), pg_database.datname, 'connect');
`
	}
	return `
SELECT datname,
       pg_database_size(datname) AS size
FROM pg_database
WHERE pg_database.datistemplate = false
  AND (has_database_privilege((SELECT CURRENT_USER), datname, 'connect')
       OR pg_has_role((SELECT CURRENT_USER), 'pg_read_all_stats', 'MEMBER'));
`
}

func queryDatabaseConflicts() string {
	// definition by version: https://pgpedia.info/p/pg_stat_database_conflicts.html
	// docs: https://www.postgresql.org/docs/current/monitoring-stats.html#MONITORING-PG-STAT-DATABASE-CONFLICTS-VIEW
	// code: https://github.com/postgres/postgres/blob/366283961ac0ed6d89014444c6090f3fd02fce0a/src/backend/catalog/system_views.sql#L1058

	return `
SELECT stat.datname,
       confl_tablespace,
       confl_lock,
       confl_snapshot,
       confl_bufferpin,
       confl_deadlock
FROM pg_stat_database_conflicts stat
         INNER JOIN
     pg_database
     ON pg_database.datname = stat.datname
WHERE pg_database.datistemplate = false;
`
}

func queryDatabaseLocks() string {
	// definition by version: https://pgpedia.info/p/pg_locks.html
	// docs: https://www.postgresql.org/docs/current/view-pg-locks.html

	return `
SELECT pg_database.datname,
       mode,
       granted,
       count(mode) AS locks_count
FROM pg_locks
         INNER JOIN
     pg_database
     ON pg_database.oid = pg_locks.database
WHERE pg_database.datistemplate = false
GROUP BY datname,
         mode,
         granted
ORDER BY datname,
         mode;
`
}
