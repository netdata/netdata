// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"database/sql"
	"strings"
)

func (c *Collector) collectNullColumns() error {
	return c.queryEachDatabase("column statistics", c.collectNullColumnsIn)
}

func (c *Collector) collectNullColumnsIn(db *sql.DB) error {
	filtered := c.MaxDBTables > 0
	var args []any
	if filtered {
		ids := c.relationsFor(db).tables.oids()
		if len(ids) == 0 {
			return nil
		}
		args = []any{ids}
	}
	q := queryColumnNullStats(filtered)
	counts := make(map[tableKey]int64)

	var dbname, schema, table string
	var nullPerc int64
	err := c.queryRowsIn(db, q, func(column, value string, rowEnd bool) {
		switch column {
		case "datname":
			dbname = value
		case "schemaname":
			schema = value
		case "relname":
			table = value
		case "null_percent":
			nullPerc = parseInt(value)
		}
		if !rowEnd {
			return
		}
		if nullPerc == 100 {
			counts[tableKey{db: dbname, schema: schema, name: table}]++
		}
	}, args...)
	if err != nil {
		for _, m := range c.mx.tables {
			if m.owner == db {
				m.nullValid = false
			}
		}
		return err
	}
	for key, m := range c.mx.tables {
		if m.owner != db {
			continue
		}
		m.nullValid = m.updated
		if !m.updated {
			continue
		}
		count := counts[key]
		if count > 0 || m.nullColumns != nil {
			m.nullColumns = new(count)
		}
	}
	return nil
}

func queryColumnNullStats(filtered bool) string {
	q := `
SELECT current_database()        AS datname,
       nspname                   AS schemaname,
       relname,
       st.attname,
       typname,
       (st.null_frac * 100)::int AS null_percent,
       case
           when st.n_distinct >= 0
               then st.n_distinct
           else
               abs(st.n_distinct) * reltuples
           end                   AS "distinct"
FROM pg_class c
         JOIN
     pg_namespace ns
     ON
         (ns.oid = relnamespace)
         JOIN
     pg_attribute at
     ON
         (c.oid = attrelid)
         JOIN
     pg_type t
     ON
         (t.oid = atttypid)
         JOIN
     pg_stats st
     ON
         (st.schemaname = ns.nspname AND st.tablename = relname AND st.attname = at.attname AND NOT st.inherited)
WHERE relkind = 'r'
  AND nspname NOT LIKE E'pg\\_%'
  AND nspname != 'information_schema'
  AND NOT attisdropped
  AND attstattarget IS DISTINCT FROM 0
  AND reltuples >= 100
ORDER BY nspname,
         relname,
         st.attname;
`
	if filtered {
		q = strings.Replace(q, "WHERE relkind", "WHERE c.oid = ANY($1::oid[]) AND relkind", 1)
	}
	return q
}
