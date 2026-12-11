// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"fmt"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// columnAggregate says how a column's value is derived from the rows of one statement identity.
type columnAggregate int

const (
	aggRowID          columnAggregate = iota // the identity values as a JSON array
	aggKey                                   // an identity value
	aggCatalog                               // a name resolved from the system catalogs
	aggSum                                   // sum over the rows
	aggMin                                   // minimum over the rows with executions
	aggMax                                   // maximum over the rows with executions
	aggMean                                  // total over executions
	aggStddev                                // pooled population standard deviation
	aggLatest                                // value from the most recent bucket
	aggLatestNonEmpty                        // most recent non-empty value
	aggErrorLevel                            // most recent error level, 0 when no row recorded an error
	aggLatestError                           // value from the most recent row that recorded an error
	aggOldestBucket                          // start of the oldest retained bucket
	aggDistinctCount                         // number of distinct non-NULL values
	aggTopRowID                              // the Row ID, over keys, of the identity with the most total time
)

// statementKeys are the view columns that identify a statement within its database, in rowId order.
// pg_stat_statements keys its rows by (userid, dbid, queryid, toplevel); pg_stat_monitor also keys them by bucket,
// plan, parent statement, application and client, of which application and client stay in the identity and the
// rest are aggregated away.
var statementKeys = []string{"userid", "queryid", "toplevel", "application_name", "client_ip"}

// identityKeys returns the view columns that identify a statement, in rowId order: the database key, then the
// statementKeys the view has.
func identityKeys(viewCols map[string]bool) []string {
	keys := []string{databaseKey(viewCols)}
	for _, key := range statementKeys {
		if viewCols[key] {
			keys = append(keys, key)
		}
	}
	return keys
}

// databaseKey returns the view column that identifies the database: dbid, or datname in pg_stat_monitor 1.x, whose
// view has no dbid (and whose userid is a regrole, which compares with an oid as is).
func databaseKey(viewCols map[string]bool) string {
	switch {
	case viewCols["dbid"]:
		return "dbid"
	case viewCols["datname"]:
		return "datname"
	default:
		return ""
	}
}

// bucketColumn orders pg_stat_monitor rows by time; pg_stat_statements has no buckets.
const bucketColumn = "bucket_start_time"

// statementColumn defines a top-queries column and how the query derives it from the source view.
type statementColumn struct {
	funcapi.ColumnMeta

	// sources are the view columns that provide the value, in preference order: PostgreSQL renamed several.
	sources []string
	agg     columnAggregate
	// count is the Name of the execution counter column (calls or plans) that weights means and stddevs and gates
	// min/max.
	count string
	// total is the Name of the column whose sum divides by count for a mean or a stddev.
	total string
	// format wraps the source value, for example to cast it to text.
	format string
	// expr is the catalog expression of an aggCatalog column.
	expr string
	// keys are the identity keys of an aggTopRowID column.
	keys []string

	// src, countSrc and totalSrc are the view columns resolved for this source.
	src      string
	countSrc string
	totalSrc string

	// sortOpt indicates whether this column appears in the sort dropdown
	sortOpt bool
	// sortLbl is the label shown in the sort dropdown
	sortLbl string
	// defaultSort indicates whether this is the default sort column
	defaultSort bool
}

// funcapi.SortableColumn interface implementation.
func (c statementColumn) IsSortOption() bool  { return c.sortOpt }
func (c statementColumn) SortLabel() string   { return c.sortLbl }
func (c statementColumn) IsDefaultSort() bool { return c.defaultSort }
func (c statementColumn) ColumnName() string  { return c.Name }
func (c statementColumn) SortColumn() string  { return "" }

func (c statementColumn) wrap(value string) string {
	if c.format == "" {
		return value
	}
	return fmt.Sprintf(c.format, value)
}

// rankStatementsSQL returns the statements with the largest sortCol values.
func rankStatementsSQL(statements, sortCol string, limit int) string {
	return statements + fmt.Sprintf("ORDER BY q.\"%s\" DESC NULLS LAST\nLIMIT %d\n", sortCol, limit)
}

// statementsSQL groups provider rows by their shared statement identity before joining database and role
// names. LEFT JOIN preserves rows for missing catalog objects. Top Queries runs in autocommit, including
// through statement poolers, so built-in functions, types and operators must be independent of search_path.
// Both callers supply their own column definitions; no request value becomes a SQL identifier.
func statementsSQL(src statsView, viewCols map[string]bool, cols []statementColumn, keys []string, fromSuffix string) string {
	dbKey, dbCatalogColumn := keys[0], "oid"
	if dbKey == "datname" {
		dbCatalogColumn = "datname"
	}

	from := src.qualifiedView()
	if top := slices.IndexFunc(cols, func(col statementColumn) bool { return col.agg == aggTopRowID }); top >= 0 {
		from, fromSuffix = identityTotalsSQL(cols[top], from, fromSuffix), ""
	}

	var inner, outer, groupBy []string
	for _, key := range keys {
		inner = append(inner, fmt.Sprintf("s.%s AS k_%s", key, key))
		groupBy = append(groupBy, "s."+key)
	}
	for _, col := range cols {
		switch col.agg {
		case aggRowID:
			outer = append(outer, fmt.Sprintf(`%s AS "%s"`, rowIDSQL(keys, "q.k_"), col.Name))
		case aggKey:
			outer = append(outer, fmt.Sprintf(`%s AS "%s"`, col.wrap("q.k_"+col.src), col.Name))
		case aggCatalog:
			outer = append(outer, fmt.Sprintf(`%s AS "%s"`, col.expr, col.Name))
		default:
			inner = append(inner, fmt.Sprintf(`%s AS "%s"`, aggregateExpr(col, viewCols), col.Name))
			outer = append(outer, fmt.Sprintf(`q."%s"`, col.Name))
		}
	}

	return fmt.Sprintf(`
SELECT %s
FROM (
  SELECT %s
  FROM %s s
  %s
  GROUP BY %s
) q
LEFT JOIN pg_catalog.pg_database d ON d.%s OPERATOR(pg_catalog.=) q.k_%s
LEFT JOIN pg_catalog.pg_roles r ON r.oid OPERATOR(pg_catalog.=) q.k_userid
`,
		strings.Join(outer, ", "),
		strings.Join(inner, ", "),
		from,
		fromSuffix,
		strings.Join(groupBy, ", "),
		dbCatalogColumn, dbKey,
	)
}

// identityTotalColumn is the total time of a view row's statement identity, which ranks the identities of an
// aggTopRowID column.
const identityTotalColumn = "identityTotal"

// identityTotalsSQL reads the view rows with the identityTotalColumn of the aggTopRowID column col. The join and filter
// of fromSuffix apply first, so each total counts the rows that group.
func identityTotalsSQL(col statementColumn, view, fromSuffix string) string {
	partition := make([]string, len(col.keys))
	for i, key := range col.keys {
		partition[i] = "s." + key
	}
	return fmt.Sprintf(`(SELECT s.*, pg_catalog.sum(s.%s) OVER (PARTITION BY %s) AS "%s"
    FROM %s s
    %s)`, col.totalSrc, strings.Join(partition, ", "), identityTotalColumn, view, fromSuffix)
}

// rowIDSQL builds the Row ID of a statement from its identity keys, each read as prefix+key.
func rowIDSQL(keys []string, prefix string) string {
	values := make([]string, len(keys))
	for i, key := range keys {
		values[i] = prefix + key
	}
	return fmt.Sprintf("pg_catalog.json_build_array(%s)::pg_catalog.text", strings.Join(values, ", "))
}

// aggregateExpr returns the aggregate of a column over the view rows (alias s) of one statement identity.
func aggregateExpr(col statementColumn, viewCols map[string]bool) string {
	value := col.wrap("s." + col.src)
	executed := fmt.Sprintf("s.%s OPERATOR(pg_catalog.>) 0", col.countSrc)
	const errored = "s.elevel OPERATOR(pg_catalog.>) 0"

	switch col.agg {
	case aggSum:
		sqlType := "pg_catalog.float8"
		if col.Type == funcapi.FieldTypeInteger {
			sqlType = "pg_catalog.int8"
		}
		return fmt.Sprintf("pg_catalog.sum(%s)::%s", value, sqlType)
	case aggMin:
		return fmt.Sprintf("pg_catalog.min(%s) FILTER (WHERE %s)", value, executed)
	case aggMax:
		return fmt.Sprintf("pg_catalog.max(%s) FILTER (WHERE %s)", value, executed)
	case aggMean:
		return fmt.Sprintf("CASE WHEN pg_catalog.sum(s.%[1]s) OPERATOR(pg_catalog.<>) 0 THEN "+
			"pg_catalog.sum(s.%[2]s) OPERATOR(pg_catalog./) pg_catalog.sum(s.%[1]s)::pg_catalog.float8 END", col.countSrc, col.totalSrc)
	case aggStddev:
		// Pooled population variance: sum(n*stddev^2 + total^2/n)/N - (sum(total)/N)^2, over rows with
		// executions. A single row keeps its own value, avoiding floating-point cancellation.
		return fmt.Sprintf(`CASE WHEN pg_catalog.count(*) FILTER (WHERE %[1]s) OPERATOR(pg_catalog.<=) 1
 THEN pg_catalog.max(%[2]s) FILTER (WHERE %[1]s)
 ELSE pg_catalog.sqrt(GREATEST(
   (pg_catalog.sum(
     (s.%[3]s OPERATOR(pg_catalog.*) pg_catalog.power(%[2]s, 2)) OPERATOR(pg_catalog.+)
     (pg_catalog.power(s.%[4]s, 2) OPERATOR(pg_catalog./) s.%[3]s)
   ) FILTER (WHERE %[1]s) OPERATOR(pg_catalog./) pg_catalog.sum(s.%[3]s)::pg_catalog.float8)
   OPERATOR(pg_catalog.-) pg_catalog.power(pg_catalog.sum(s.%[4]s) OPERATOR(pg_catalog./) pg_catalog.sum(s.%[3]s)::pg_catalog.float8, 2),
   0)) END`, executed, value, col.countSrc, col.totalSrc)
	case aggLatest:
		return col.latestExpr("", viewCols)
	case aggLatestNonEmpty:
		return col.latestExpr(value+" OPERATOR(pg_catalog.<>) ''", viewCols)
	case aggErrorLevel:
		return fmt.Sprintf("COALESCE(%s, 0)", col.latestExpr(errored, viewCols))
	case aggLatestError:
		return col.latestExpr(errored, viewCols)
	case aggOldestBucket:
		// Epoch milliseconds for the datetime transform. pg_stat_monitor before 2.0 returns the bucket start as text
		// without a time zone, in its backend's local time; the cast reads it in the session time zone.
		return fmt.Sprintf("(pg_catalog.date_part('epoch', pg_catalog.min(%s)::pg_catalog.timestamptz) "+
			"OPERATOR(pg_catalog.*) 1000)::pg_catalog.int8", value)
	case aggDistinctCount:
		return fmt.Sprintf("pg_catalog.count(DISTINCT %s)", value)
	case aggTopRowID:
		rowID := rowIDSQL(col.keys, "s.")
		return fmt.Sprintf(`(pg_catalog.array_agg(%[1]s ORDER BY s."%[2]s" DESC NULLS LAST, %[1]s))[1]`, rowID, identityTotalColumn)
	default:
		panic(fmt.Sprintf("column %s: aggregate %d has no view expression", col.Name, col.agg))
	}
}

// latestExpr picks a value from the most recent bucket among the rows matching filter.
func (col statementColumn) latestExpr(filter string, viewCols map[string]bool) string {
	value := col.wrap("s." + col.src)
	var where string
	if filter != "" {
		where = " FILTER (WHERE " + filter + ")"
	}
	if !viewCols[bucketColumn] {
		return fmt.Sprintf("pg_catalog.max(%s)%s", value, where)
	}
	order := "s." + bucketColumn + " DESC"
	if col.src == "query" {
		// Plans in the same bucket can carry different literal values. Pick a repeatable statement text.
		order += ", " + value
	}
	return fmt.Sprintf("(pg_catalog.array_agg(%s ORDER BY %s)%s)[1]", value, order, where)
}
