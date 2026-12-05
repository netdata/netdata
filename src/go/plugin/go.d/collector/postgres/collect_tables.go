// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"database/sql"
	"strings"
	"time"
)

// collectTables reads the table statistics and the table I/O statistics of every collected database. Each query has
// its own failure state; the I/O statistics establish a table's identity on their own when the statistics are not read.
func (c *Collector) collectTables(now time.Time) {
	interval := c.updateInterval()
	c.forEachDatabase(func(name string, db *sql.DB) {
		statsRead := c.runDatabaseQuery(
			now,
			opTableStats,
			interval,
			name,
			func() error { return c.collectTableStatsIn(db) },
		)
		c.runDatabaseQuery(now, opTableIO, interval, name, func() error { return c.collectTableIOIn(db, statsRead) })
	})
}

func (c *Collector) collectTableStatsIn(db *sql.DB) error {
	args, skip := c.selectionArgs(db, false)
	if skip {
		return nil
	}
	q := queryStatUserTables(args != nil)

	var dbname, schema, name string
	var oid uint32
	var m *tableMetrics
	var staged []*tableMetrics
	err := c.queryRowsIn(db, q, func(column, value string, rowEnd bool) {
		if value == "" && strings.HasPrefix(column, "last_") {
			value = "-1"
		}
		switch column {
		case "relid":
			oid = uint32(parseInt(value))
		case "datname":
			dbname = value
		case "schemaname":
			schema = value
		case "relname":
			name = value
			m = newTableMetrics(db, oid, name, dbname, schema)
			if old, ok := c.mx.tables[m.key()]; ok && old.owner == db && old.oid == oid {
				*m = *old
			}
			m.updated = true
		case "parent_relname":
			m.parentName = value
		case "seq_scan":
			m.seqScan = parseInt(value)
		case "seq_tup_read":
			m.seqTupRead = parseInt(value)
		case "idx_scan":
			m.idxScan = parseInt(value)
		case "idx_tup_fetch":
			m.idxTupFetch = parseInt(value)
		case "n_tup_ins":
			m.nTupIns = parseInt(value)
		case "n_tup_upd":
			m.nTupUpd.last = parseInt(value)
		case "n_tup_del":
			m.nTupDel = parseInt(value)
		case "n_tup_hot_upd":
			m.nTupHotUpd.last = parseInt(value)
		case "n_live_tup":
			m.nLiveTup = parseInt(value)
		case "n_dead_tup":
			m.nDeadTup = parseInt(value)
		case "last_vacuum":
			m.lastVacuumAgo = parseFloatTruncated(value)
		case "last_autovacuum":
			m.lastAutoVacuumAgo = parseFloatTruncated(value)
		case "last_analyze":
			m.lastAnalyzeAgo = parseFloatTruncated(value)
		case "last_autoanalyze":
			m.lastAutoAnalyzeAgo = parseFloatTruncated(value)
		case "vacuum_count":
			m.vacuumCount = parseInt(value)
		case "autovacuum_count":
			m.autovacuumCount = parseInt(value)
		case "analyze_count":
			m.analyzeCount = parseInt(value)
		case "autoanalyze_count":
			m.autoAnalyzeCount = parseInt(value)
		case "total_relation_size":
			m.totalSize = parseInt(value)
		}
		if rowEnd {
			staged = append(staged, m)
		}
	}, args...)
	if err != nil {
		for _, m := range c.mx.tables {
			if m.owner == db {
				m.sampled = false
			}
		}
		return err
	}
	seen := make(map[tableKey]bool, len(staged))
	for _, m := range staged {
		key := m.key()
		c.mx.tables[key] = m
		seen[key] = true
	}
	for key, m := range c.mx.tables {
		if m.owner == db && !seen[key] {
			delete(c.mx.tables, key)
		}
	}
	return nil
}

func (c *Collector) collectTableIOIn(db *sql.DB, statsComplete bool) error {
	args, skip := c.selectionArgs(db, false)
	if skip {
		return nil
	}
	q := queryStatIOUserTables(args != nil)

	var dbname, schema, name string
	var m *tableMetrics
	var oid uint32
	staged := make(map[uint32]*tableMetrics)
	var accepted bool
	err := c.queryRowsIn(db, q, func(column, value string, rowEnd bool) {
		if value == "" && column != "parent_relname" {
			value = "-1"
		}
		switch column {
		case "relid":
			oid = uint32(parseInt(value))
		case "datname":
			dbname = value
		case "schemaname":
			schema = value
		case "relname":
			name = value
			m = newTableMetrics(db, oid, name, dbname, schema)
			old := c.mx.tables[m.key()]
			matches := old != nil && old.owner == db && old.oid == oid
			// A successful stats observation owns this cycle's identity. Otherwise
			// this complete I/O observation can establish an identity independently.
			accepted = !statsComplete || (matches && old.updated)
			if matches {
				*m = *old
			}
			m.ioUpdated = true
		case "parent_relname":
			m.parentName = value
		case "heap_blks_read_bytes":
			m.heapBlksRead.last = parseInt(value)
		case "heap_blks_hit_bytes":
			m.heapBlksHit.last = parseInt(value)
		case "idx_blks_read_bytes":
			m.idxBlksRead.last = parseInt(value)
		case "idx_blks_hit_bytes":
			m.idxBlksHit.last = parseInt(value)
		case "toast_blks_read_bytes":
			m.toastBlksRead.last = parseInt(value)
		case "toast_blks_hit_bytes":
			m.toastBlksHit.last = parseInt(value)
		case "tidx_blks_read_bytes":
			m.tidxBlksRead.last = parseInt(value)
		case "tidx_blks_hit_bytes":
			m.tidxBlksHit.last = parseInt(value)
		}
		if rowEnd && accepted {
			staged[oid] = m
		}
	}, args...)
	if err != nil {
		for _, m := range c.mx.tables {
			if m.owner == db {
				m.ioSampled = false
			}
		}
		return err
	}
	for _, m := range staged {
		c.mx.tables[m.key()] = m
	}
	for key, m := range c.mx.tables {
		if m.owner != db {
			continue
		}
		if current := staged[m.oid]; current != nil && (current.name != m.name || current.schema != m.schema) {
			delete(c.mx.tables, key)
			continue
		}
		if !m.ioUpdated {
			m.ioSampled = false
		}
	}
	return nil
}

func queryStatUserTables(filtered bool) string {
	q := `
SELECT current_database()                                   as datname,
       relid,
       schemaname,
       relname,
       inh.parent_relname,
       seq_scan,
       seq_tup_read,
       idx_scan,
       idx_tup_fetch,
       n_tup_ins,
       n_tup_upd,
       n_tup_del,
       n_tup_hot_upd,
       n_live_tup,
       n_dead_tup,
       EXTRACT(epoch from now() - last_vacuum)              as last_vacuum,
       EXTRACT(epoch from now() - last_autovacuum)          as last_autovacuum,
       EXTRACT(epoch from now() - last_analyze)             as last_analyze,
       EXTRACT(epoch from now() - last_autoanalyze)         as last_autoanalyze,
       vacuum_count,
       autovacuum_count,
       analyze_count,
       autoanalyze_count,
       pg_total_relation_size(quote_ident(schemaname) || '.' || quote_ident(relname)) as total_relation_size
FROM pg_stat_user_tables
LEFT JOIN(
    SELECT 
      c.oid AS child_oid, 
      p.relname AS parent_relname 
    FROM 
      pg_inherits 
      JOIN pg_class AS c ON (inhrelid = c.oid) 
      JOIN pg_class AS p ON (inhparent = p.oid)
  ) AS inh ON inh.child_oid = relid 
WHERE has_schema_privilege(schemaname, 'USAGE');
`
	if filtered {
		q = strings.Replace(q, "WHERE has_schema_privilege", "WHERE relid = ANY($1::oid[]) AND has_schema_privilege", 1)
	}
	return q
}

func queryStatIOUserTables(filtered bool) string {
	q := `
SELECT current_database()                                       AS datname,
       relid,
       schemaname,
       relname,
       inh.parent_relname,
       heap_blks_read * current_setting('block_size')::numeric  AS heap_blks_read_bytes,
       heap_blks_hit * current_setting('block_size')::numeric   AS heap_blks_hit_bytes,
       idx_blks_read * current_setting('block_size')::numeric   AS idx_blks_read_bytes,
       idx_blks_hit * current_setting('block_size')::numeric    AS idx_blks_hit_bytes,
       toast_blks_read * current_setting('block_size')::numeric AS toast_blks_read_bytes,
       toast_blks_hit * current_setting('block_size')::numeric  AS toast_blks_hit_bytes,
       tidx_blks_read * current_setting('block_size')::numeric  AS tidx_blks_read_bytes,
       tidx_blks_hit * current_setting('block_size')::numeric   AS tidx_blks_hit_bytes
FROM pg_statio_user_tables
LEFT JOIN(
    SELECT 
      c.oid AS child_oid, 
      p.relname AS parent_relname 
    FROM 
      pg_inherits 
      JOIN pg_class AS c ON (inhrelid = c.oid) 
      JOIN pg_class AS p ON (inhparent = p.oid)
  ) AS inh ON inh.child_oid = relid
WHERE has_schema_privilege(schemaname, 'USAGE');
`
	if filtered {
		q = strings.Replace(q, "WHERE has_schema_privilege", "WHERE relid = ANY($1::oid[]) AND has_schema_privilege", 1)
	}
	return q
}
