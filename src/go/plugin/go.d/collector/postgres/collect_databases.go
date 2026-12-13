// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"slices"
	"time"
)

func (c *Collector) collectDatabases(now time.Time) error {
	return c.runQueries(now, []collectionQuery{
		{opDatabaseStats, c.collectDatabaseStats, true},
		{opDatabaseSize, c.collectDatabaseSize, true},
		// Recovery conflicts happen only on a standby.
		{opDatabaseConflicts, c.collectDatabaseConflicts, c.server.inRecovery},
		{opDatabaseLocks, c.collectDatabaseLocks, true},
	})
}

func (c *Collector) collectDatabaseStats() error {
	q := queryDatabaseStats()

	var m *dbMetrics
	err := c.queryRows(q, func(column, value string, _ bool) {
		switch column {
		case "datname":
			m = c.getDBMetrics(value)
			m.statsRead = true
		case "numbackends":
			m.numBackends = parseInt(value)
		case "datconnlimit":
			m.datConnLimit = parseInt(value)
		case "xact_commit":
			m.xactCommit.last = parseInt(value)
		case "xact_rollback":
			m.xactRollback.last = parseInt(value)
		case "blks_read_bytes":
			m.blksRead.last = parseInt(value)
		case "blks_hit_bytes":
			m.blksHit.last = parseInt(value)
		case "tup_returned":
			m.tupReturned.last = parseInt(value)
		case "tup_fetched":
			m.tupFetched.last = parseInt(value)
		case "tup_inserted":
			m.tupInserted = parseInt(value)
		case "tup_updated":
			m.tupUpdated = parseInt(value)
		case "tup_deleted":
			m.tupDeleted = parseInt(value)
		case "conflicts":
			m.conflicts = parseInt(value)
		case "temp_files":
			m.tempFiles = parseInt(value)
		case "temp_bytes":
			m.tempBytes = parseInt(value)
		case "deadlocks":
			m.deadlocks = parseInt(value)
		}
	})
	if err != nil {
		// A failed read keeps none of its rows.
		for _, m := range c.mx.dbs {
			m.statsRead = false
		}
	}
	return err
}

func (c *Collector) collectDatabaseSize() error {
	q := queryDatabaseSize(c.server.version)

	var m *dbMetrics
	err := c.queryRows(q, func(column, value string, _ bool) {
		switch column {
		case "datname":
			m = c.getDBMetrics(value)
		case "size":
			m.size = new(parseInt(value))
		}
	})
	if err != nil {
		for _, m := range c.mx.dbs {
			m.size = nil
		}
	}
	return err
}

func (c *Collector) collectDatabaseConflicts() error {
	q := queryDatabaseConflicts()

	var m *dbMetrics
	err := c.queryRows(q, func(column, value string, _ bool) {
		switch column {
		case "datname":
			m = c.getDBMetrics(value)
			m.conflictsRead = true
		case "confl_tablespace":
			m.conflTablespace = parseInt(value)
		case "confl_lock":
			m.conflLock = parseInt(value)
		case "confl_snapshot":
			m.conflSnapshot = parseInt(value)
		case "confl_bufferpin":
			m.conflBufferpin = parseInt(value)
		case "confl_deadlock":
			m.conflDeadlock = parseInt(value)
		}
	})
	if err != nil {
		for _, m := range c.mx.dbs {
			m.conflictsRead = false
		}
	}
	return err
}

func (c *Collector) collectDatabaseLocks() error {
	q := queryDatabaseLocks()

	var m *dbMetrics
	var mode string
	var granted bool
	return c.queryRows(q, func(column, value string, _ bool) {
		switch column {
		case "datname":
			m = c.getDBMetrics(value)
		case "mode":
			mode = value
		case "granted":
			granted = value == "true" || value == "t"
		case "locks_count":
			i := slices.Index(lockModes[:], mode)
			if i < 0 {
				return
			}
			if granted {
				m.locksHeld[i] = parseInt(value)
				c.mx.locksHeld += m.locksHeld[i]
			} else {
				m.locksAwaited[i] = parseInt(value)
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
