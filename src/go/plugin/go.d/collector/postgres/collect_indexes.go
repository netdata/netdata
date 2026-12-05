// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"database/sql"
	"maps"
	"strings"
)

func (c *Collector) doQueryIndexesMetrics() error {
	if err := c.doQueryStatUserIndexes(); err != nil {
		return err
	}

	return nil
}

func (c *Collector) doQueryStatUserIndexes() error {
	return c.queryEachDatabase("index statistics", c.doDBQueryStatUserIndexes)
}

func (c *Collector) doDBQueryStatUserIndexes(db *sql.DB) error {
	filtered := c.MaxDBIndexes > 0
	var args []any
	if filtered {
		ids := c.relationsFor(db).indexes.oids()
		if len(ids) == 0 {
			return nil
		}
		args = []any{ids}
	}
	q := queryStatUserIndexes(filtered)

	var dbname, schema, table, name string
	var oid uint32
	var m *indexMetrics
	var staged []*indexMetrics
	err := c.doDBQuery(db, q, func(column, value string, rowEnd bool) {
		switch column {
		case "indexrelid":
			oid = uint32(parseInt(value))
		case "datname":
			dbname = value
		case "schemaname":
			schema = value
		case "relname":
			table = value
		case "indexrelname":
			name = removeSpaces(value)
			m = &indexMetrics{owner: db, oid: oid, db: dbname, schema: schema, name: name, relname: value, table: table}
			if old, ok := c.mx.indexes[m.key()]; ok && old.owner == db && old.oid == oid {
				*m = *old
				m.relname = value
			}
			m.updated = true
		case "parent_relname":
			m.parentTable = value
		case "idx_scan":
			m.idxScan = parseInt(value)
		case "idx_tup_read":
			m.idxTupRead = parseInt(value)
		case "idx_tup_fetch":
			m.idxTupFetch = parseInt(value)
		case "size":
			m.size = parseInt(value)
		}
		if rowEnd {
			staged = append(staged, m)
		}
	}, args...)
	if err != nil {
		return err
	}
	// Index names that differ only in whitespace share one chart identity; the lowest OID keeps it.
	batch := make(map[indexKey]*indexMetrics, len(staged))
	for _, m := range staged {
		if prev := batch[m.key()]; prev == nil || m.oid < prev.oid {
			batch[m.key()] = m
		}
	}
	maps.Copy(c.mx.indexes, batch)
	for key, m := range c.mx.indexes {
		if m.owner == db && batch[key] == nil {
			delete(c.mx.indexes, key)
		}
	}
	return nil
}

func queryStatUserIndexes(filtered bool) string {
	q := `
SELECT current_database()                                as datname,
       indexrelid,
       schemaname,
       relname,
       indexrelname,
       inh.parent_relname,
       idx_scan,
       idx_tup_read,
       idx_tup_fetch,
       pg_relation_size(quote_ident(schemaname) || '.' || quote_ident(indexrelname)::text) as size
FROM pg_stat_user_indexes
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
		q = strings.Replace(q, "WHERE has_schema_privilege", "WHERE indexrelid = ANY($1::oid[]) AND has_schema_privilege", 1)
	}
	return q
}
