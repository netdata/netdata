// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"database/sql"
	"strings"
	"time"
)

func (c *Collector) collectBloat(now time.Time) {
	c.queryEachDatabase(now, opBloat, c.slowQueryInterval(), c.collectBloatIn)
}

func (c *Collector) collectBloatIn(db *sql.DB) error {
	filtered := c.MaxDBTables > 0 || c.MaxDBIndexes > 0
	var args []any
	if filtered {
		r := c.relationsFor(db)
		var tables, indexes []uint32
		if c.MaxDBTables > 0 {
			tables = r.tables.oids()
		}
		if c.MaxDBIndexes > 0 {
			indexes = r.indexes.oids()
		}
		if c.MaxDBTables > 0 && c.MaxDBIndexes > 0 && len(tables) == 0 && len(indexes) == 0 {
			return nil
		}
		args = []any{tables, indexes}
	}
	q := queryBloat(filtered)
	type result struct {
		database, schema, table, index string
		tableWasted, indexWasted       int64
	}
	var results []result

	var dbname, schema, table, iname string
	var tableWasted, idxWasted int64
	err := c.queryRowsIn(db, q, func(column, value string, rowEnd bool) {
		switch column {
		case "db":
			dbname = value
		case "schemaname":
			schema = value
		case "tablename":
			table = value
		case "wastedbytes":
			tableWasted = parseFloatTruncated(value)
		case "iname":
			iname = value
		case "wastedibytes":
			idxWasted = parseFloatTruncated(value)
		}
		if !rowEnd {
			return
		}
		results = append(results, result{dbname, schema, table, iname, tableWasted, idxWasted})
	}, args...)
	if err != nil {
		for _, m := range c.mx.tables {
			if m.owner == db {
				m.bloatValid = false
			}
		}
		for _, m := range c.mx.indexes {
			if m.owner == db {
				m.bloatValid = false
			}
		}
		return err
	}
	for _, m := range c.mx.tables {
		if m.owner == db {
			// A missing detail sample cannot supply the size for this observation.
			m.bloatValid = m.updated
			if !m.updated || m.bloatSize == nil {
				continue
			}
			m.bloatSize, m.bloatSizePerc = new(int64(0)), new(int64(0))
		}
	}
	for _, m := range c.mx.indexes {
		if m.owner == db {
			m.bloatValid = m.updated
			if !m.updated || m.bloatSize == nil {
				continue
			}
			m.bloatSize, m.bloatSizePerc = new(int64(0)), new(int64(0))
		}
	}
	for _, row := range results {
		if v := c.mx.tables[tableKey{db: row.database, schema: row.schema, name: row.table}]; v != nil && v.owner == db && v.updated {
			v.bloatSize, v.bloatSizePerc = new(row.tableWasted), new(calcPercentage(row.tableWasted, v.totalSize))
		}
		if row.index == "?" {
			continue
		}
		// Index metrics are keyed by the chart-safe name; names that differ only in whitespace share that key,
		// so the PostgreSQL name selects the index that holds it.
		key := indexKey{db: row.database, schema: row.schema, table: row.table, name: chartSafeName(row.index)}
		if v := c.mx.indexes[key]; v != nil && v.owner == db && v.updated && v.relname == row.index {
			v.bloatSize, v.bloatSizePerc = new(row.indexWasted), new(calcPercentage(row.indexWasted, v.size))
		}
	}
	return nil
}

// The following query for bloat was taken from the venerable check_postgres
// script (https://bucardo.org/check_postgres/), which is:
//
// Copyright (c) 2007-2017 Greg Sabino Mullane
//------------------------------------------------------------------------------

func queryBloat(filtered bool) string {
	q := `
SELECT
  current_database() AS db, schemaname, tablename, reltuples::bigint AS tups, relpages::bigint AS pages, otta,
  ROUND(CASE WHEN otta=0 OR sml.relpages=0 OR sml.relpages=otta THEN 0.0 ELSE sml.relpages/otta::numeric END,1) AS tbloat,
  CASE WHEN relpages < otta THEN 0 ELSE relpages::bigint - otta END AS wastedpages,
  CASE WHEN relpages < otta THEN 0 ELSE bs*(sml.relpages-otta)::bigint END AS wastedbytes,
  CASE WHEN relpages < otta THEN '0 bytes'::text ELSE (bs*(relpages-otta))::bigint::text || ' bytes' END AS wastedsize,
  iname, ituples::bigint AS itups, ipages::bigint AS ipages, iotta,
  ROUND(CASE WHEN iotta=0 OR ipages=0 OR ipages=iotta THEN 0.0 ELSE ipages/iotta::numeric END,1) AS ibloat,
  CASE WHEN ipages < iotta THEN 0 ELSE ipages::bigint - iotta END AS wastedipages,
  CASE WHEN ipages < iotta THEN 0 ELSE bs*(ipages-iotta) END AS wastedibytes,
  CASE WHEN ipages < iotta THEN '0 bytes' ELSE (bs*(ipages-iotta))::bigint::text || ' bytes' END AS wastedisize,
  CASE WHEN relpages < otta THEN
    CASE WHEN ipages < iotta THEN 0 ELSE bs*(ipages-iotta::bigint) END
    ELSE CASE WHEN ipages < iotta THEN bs*(relpages-otta::bigint)
      ELSE bs*(relpages-otta::bigint + ipages-iotta::bigint) END
  END AS totalwastedbytes
FROM (
  SELECT
    nn.nspname AS schemaname,
    cc.relname AS tablename,
    COALESCE(cc.reltuples,0) AS reltuples,
    COALESCE(cc.relpages,0) AS relpages,
    COALESCE(bs,0) AS bs,
    COALESCE(CEIL((cc.reltuples*((datahdr+ma-
      (CASE WHEN datahdr%ma=0 THEN ma ELSE datahdr%ma END))+nullhdr2+4))/(bs-20::float)),0) AS otta,
    COALESCE(c2.relname,'?') AS iname, COALESCE(c2.reltuples,0) AS ituples, COALESCE(c2.relpages,0) AS ipages,
    COALESCE(CEIL((c2.reltuples*(datahdr-12))/(bs-20::float)),0) AS iotta -- very rough approximation, assumes all cols
  FROM
     pg_class cc
  JOIN pg_namespace nn ON cc.relnamespace = nn.oid AND nn.nspname <> 'information_schema'
  LEFT JOIN
  (
    SELECT
      ma,bs,foo.nspname,foo.relname,
      (datawidth+(hdr+ma-(case when hdr%ma=0 THEN ma ELSE hdr%ma END)))::numeric AS datahdr,
      (maxfracsum*(nullhdr+ma-(case when nullhdr%ma=0 THEN ma ELSE nullhdr%ma END))) AS nullhdr2
    FROM (
      SELECT
        ns.nspname, tbl.relname, hdr, ma, bs,
        SUM((1-coalesce(null_frac,0))*coalesce(avg_width, 2048)) AS datawidth,
        MAX(coalesce(null_frac,0)) AS maxfracsum,
        hdr+(
          SELECT 1+count(*)/8
          FROM pg_stats s2
          WHERE null_frac<>0 AND s2.schemaname = ns.nspname AND s2.tablename = tbl.relname
        ) AS nullhdr
      FROM pg_attribute att
      JOIN pg_class tbl ON att.attrelid = tbl.oid
      JOIN pg_namespace ns ON ns.oid = tbl.relnamespace
      LEFT JOIN pg_stats s ON s.schemaname=ns.nspname
      AND s.tablename = tbl.relname
      AND s.inherited=false
      AND s.attname=att.attname,
      (
        SELECT
          (SELECT current_setting('block_size')::numeric) AS bs,
            CASE WHEN SUBSTRING(SPLIT_PART(v, ' ', 2) FROM '#"[0-9]+.[0-9]+#"%' for '#')
              IN ('8.0','8.1','8.2') THEN 27 ELSE 23 END AS hdr,
          CASE WHEN v ~ 'mingw32' OR v ~ '64-bit' THEN 8 ELSE 4 END AS ma
        FROM (SELECT version() AS v) AS foo
      ) AS constants
      WHERE att.attnum > 0 AND tbl.relkind='r'
      GROUP BY 1,2,3,4,5
    ) AS foo
  ) AS rs
  ON cc.relname = rs.relname AND nn.nspname = rs.nspname
  LEFT JOIN pg_index i ON indrelid = cc.oid
  LEFT JOIN pg_class c2 ON c2.oid = i.indexrelid
) AS sml
WHERE sml.relpages - otta > 10 OR ipages - iotta > 10;
`
	if filtered {
		q = `WITH selected_tables AS (
 SELECT relid AS oid FROM pg_stat_user_tables
 WHERE has_schema_privilege(schemaname, 'USAGE') AND ($1::oid[] IS NULL OR relid = ANY($1::oid[]))
 UNION SELECT relid FROM pg_stat_user_indexes
 WHERE has_schema_privilege(schemaname, 'USAGE') AND ($2::oid[] IS NULL OR indexrelid = ANY($2::oid[]))
) ` + q
		q = strings.Replace(q, "pg_class cc", "pg_class cc JOIN selected_tables selected_cc ON selected_cc.oid = cc.oid", 1)
		q = strings.Replace(q, "WHERE att.attnum > 0", "WHERE tbl.oid IN (SELECT oid FROM selected_tables) AND att.attnum > 0", 1)
		q = strings.Replace(q, "ON indrelid = cc.oid", "ON indrelid = cc.oid AND ($2::oid[] IS NULL OR i.indexrelid = ANY($2::oid[]))", 1)
	}
	return q
}
