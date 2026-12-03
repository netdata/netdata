// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlquery"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const (
	topQueriesMethodID = "top-queries"
	maxQueryTextLength = 4096
	paramSort          = "__sort"
)

// queryStatsSource detects the best installed query statistics extension in the DSN database, preferring
// pg_stat_monitor. A detected source is cached; a missing one is checked again on the next call.
func (r *router) queryStatsSource(ctx context.Context, db Queryer) (queryStatsSource, error) {
	r.mu.RLock()
	cached := r.statsSource
	r.mu.RUnlock()
	if cached.found() {
		return cached, nil
	}

	var found queryStatsSource
	err := db.QueryRowContext(ctx, `SELECT extname, nspname FROM (`+preferredStatsProviderSQL+`) provider`).
		Scan(&found.name, &found.schema)
	if errors.Is(err, sql.ErrNoRows) {
		return queryStatsSource{}, nil
	}
	if err != nil {
		return queryStatsSource{}, fmt.Errorf("querying installed extensions: %w", err)
	}

	r.mu.Lock()
	r.statsSource = found
	r.mu.Unlock()
	return found, nil
}

// SQLSTATE codes of a query that names a view or column that no longer exists.
const (
	sqlStateUndefinedTable  = "42P01"
	sqlStateUndefinedColumn = "42703"
)

// detectionOutdated reports whether a query failed because the detected view or one of its columns no longer
// exists, as after ALTER EXTENSION ... UPDATE renamed a column or DROP EXTENSION removed the view.
func detectionOutdated(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == sqlStateUndefinedTable || pgErr.Code == sqlStateUndefinedColumn)
}

// detectedQueryStats returns the source and the view columns that an earlier request detected, without querying.
func (r *router) detectedQueryStats() (queryStatsSource, map[string]bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.statsSource, r.statsColumns[r.statsSource.name]
}

// queryStatsColumns returns the column names of the source view, querying them on first use.
func (r *router) queryStatsColumns(ctx context.Context, db Queryer, src queryStatsSource) (map[string]bool, error) {
	r.mu.RLock()
	cols := r.statsColumns[src.name]
	r.mu.RUnlock()
	if cols != nil {
		return cols, nil
	}

	const visibleColumns = `SELECT column_name FROM information_schema.columns
WHERE table_schema OPERATOR(pg_catalog.=) $1::pg_catalog.name AND table_name OPERATOR(pg_catalog.=) $2::pg_catalog.name`
	cols, err := readColumnNames(ctx, db, visibleColumns, src.schema, string(src.name))
	if err != nil {
		return nil, fmt.Errorf("querying %s columns: %w", src.name, err)
	}

	r.mu.Lock()
	r.statsColumns[src.name] = cols
	r.mu.Unlock()
	return cols, nil
}

// pgAgg says how a column's value is derived from the rows of one statement identity.
type pgAgg int

const (
	aggRowID          pgAgg = iota // the identity values as a JSON array
	aggKey                         // an identity value
	aggCatalog                     // a name resolved from the system catalogs
	aggSum                         // sum over the rows
	aggMin                         // minimum over the rows with executions
	aggMax                         // maximum over the rows with executions
	aggMean                        // total over executions
	aggStddev                      // pooled population standard deviation
	aggLatest                      // value from the most recent bucket
	aggLatestNonEmpty              // most recent non-empty value
	aggErrorLevel                  // most recent error level, 0 when no row recorded an error
	aggLatestError                 // value from the most recent row that recorded an error
	aggOldestBucket                // start of the oldest retained bucket
)

// statementKeys are the view columns that identify a statement within its database, in rowId order.
// pg_stat_statements keys its rows by (userid, dbid, queryid, toplevel); pg_stat_monitor also keys them by bucket,
// plan, parent statement, application and client, of which application and client stay in the identity and the
// rest are aggregated away.
var statementKeys = []string{"userid", "queryid", "toplevel", "application_name", "client_ip"}

// identityKeys returns the view columns that identify a statement, in rowId order: the database key, then the
// statementKeys the view has.
func identityKeys(view map[string]bool) []string {
	keys := []string{databaseKey(view)}
	for _, key := range statementKeys {
		if view[key] {
			keys = append(keys, key)
		}
	}
	return keys
}

// databaseKey returns the view column that identifies the database: dbid, or datname in pg_stat_monitor 1.x, whose
// view has no dbid (and whose userid is a regrole, which compares with an oid as is).
func databaseKey(view map[string]bool) string {
	switch {
	case view["dbid"]:
		return "dbid"
	case view["datname"]:
		return "datname"
	default:
		return ""
	}
}

// bucketColumn orders pg_stat_monitor rows by time; pg_stat_statements has no buckets.
const bucketColumn = "bucket_start_time"

// pgColumn defines a top-queries column and how the query derives it from the source view.
type pgColumn struct {
	funcapi.ColumnMeta

	// sources are the view columns that provide the value, in preference order: PostgreSQL renamed several.
	sources []string
	agg     pgAgg
	// count is the Name of the execution counter column (calls or plans) that weights means and stddevs and gates
	// min/max.
	count string
	// total is the Name of the column whose sum divides by count for a mean or a stddev.
	total string
	// format wraps the source value, for example to cast it to text.
	format string
	// expr is the catalog expression of an aggCatalog column.
	expr string

	// src, countSrc and totalSrc are the view columns resolved for this source.
	src      string
	countSrc string
	totalSrc string

	IsSortOption  bool
	SortLabel     string
	IsDefaultSort bool
}

func (c pgColumn) wrap(value string) string {
	if c.format == "" {
		return value
	}
	return fmt.Sprintf(c.format, value)
}

// pgColumnSet creates a ColumnSet from a slice of pgColumn.
func pgColumnSet(cols []pgColumn) funcapi.ColumnSet[pgColumn] {
	return funcapi.Columns(cols, func(c pgColumn) funcapi.ColumnMeta { return c.ColumnMeta })
}

// pgAllColumns defines every top-queries column. Order matters: it is the column index in the response.
var pgAllColumns = []pgColumn{
	// Identity and names
	{ColumnMeta: funcapi.ColumnMeta{Name: "rowId", Tooltip: "Row ID", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect, UniqueKey: true}, agg: aggRowID},
	{ColumnMeta: funcapi.ColumnMeta{Name: "queryid", Tooltip: "Query ID", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect}, sources: []string{"queryid"}, agg: aggKey, format: "%s::pg_catalog.text"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "query", Tooltip: "Query", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: true, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect, Sticky: true, FullWidth: true}, sources: []string{"query"}, agg: aggLatest},
	{ColumnMeta: funcapi.ColumnMeta{Name: "database", Tooltip: "Database", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: true, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect}, agg: aggCatalog, expr: "d.datname"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "user", Tooltip: "User", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: true, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect}, agg: aggCatalog, expr: "r.rolname"},

	// Executions
	{ColumnMeta: funcapi.ColumnMeta{Name: "calls", Tooltip: "Calls", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummarySum}, sources: []string{"calls"}, agg: aggSum, IsSortOption: true, SortLabel: "Number of Calls"},

	// Execution time (pg_stat_statements before 1.8 names them total_time, mean_time, ...)
	{ColumnMeta: funcapi.ColumnMeta{Name: "totalTime", Tooltip: "Total Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummarySum}, sources: []string{"total_exec_time", "total_time"}, agg: aggSum, IsSortOption: true, SortLabel: "Total Execution Time", IsDefaultSort: true},
	{ColumnMeta: funcapi.ColumnMeta{Name: "meanTime", Tooltip: "Mean Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummaryMax}, agg: aggMean, total: "totalTime", count: "calls", IsSortOption: true, SortLabel: "Average Execution Time"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "minTime", Tooltip: "Min Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryMin}, sources: []string{"min_exec_time", "min_time"}, agg: aggMin, count: "calls"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "maxTime", Tooltip: "Max Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryMax}, sources: []string{"max_exec_time", "max_time"}, agg: aggMax, count: "calls"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "stddevTime", Tooltip: "Stddev Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryMax}, sources: []string{"stddev_exec_time", "stddev_time"}, agg: aggStddev, total: "totalTime", count: "calls"},

	// Planning
	{ColumnMeta: funcapi.ColumnMeta{Name: "plans", Tooltip: "Plans", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"plans", "plans_calls"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "totalPlanTime", Tooltip: "Total Plan Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"total_plan_time"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "meanPlanTime", Tooltip: "Mean Plan Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryMax}, agg: aggMean, total: "totalPlanTime", count: "plans"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "minPlanTime", Tooltip: "Min Plan Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryMin}, sources: []string{"min_plan_time"}, agg: aggMin, count: "plans"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "maxPlanTime", Tooltip: "Max Plan Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryMax}, sources: []string{"max_plan_time"}, agg: aggMax, count: "plans"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "stddevPlanTime", Tooltip: "Stddev Plan Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryMax}, sources: []string{"stddev_plan_time"}, agg: aggStddev, total: "totalPlanTime", count: "plans"},

	// Rows
	{ColumnMeta: funcapi.ColumnMeta{Name: "rows", Tooltip: "Rows", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummarySum}, sources: []string{"rows", "rows_retrieved"}, agg: aggSum, IsSortOption: true, SortLabel: "Rows Returned"},

	// Buffers
	{ColumnMeta: funcapi.ColumnMeta{Name: "sharedBlksHit", Tooltip: "Shared Blocks Hit", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummarySum}, sources: []string{"shared_blks_hit"}, agg: aggSum, IsSortOption: true, SortLabel: "Shared Blocks Hit (Cache)"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "sharedBlksRead", Tooltip: "Shared Blocks Read", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummarySum}, sources: []string{"shared_blks_read"}, agg: aggSum, IsSortOption: true, SortLabel: "Shared Blocks Read (Disk I/O)"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "sharedBlksDirtied", Tooltip: "Shared Blocks Dirtied", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"shared_blks_dirtied"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "sharedBlksWritten", Tooltip: "Shared Blocks Written", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"shared_blks_written"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "localBlksHit", Tooltip: "Local Blocks Hit", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"local_blks_hit"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "localBlksRead", Tooltip: "Local Blocks Read", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"local_blks_read"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "localBlksDirtied", Tooltip: "Local Blocks Dirtied", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"local_blks_dirtied"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "localBlksWritten", Tooltip: "Local Blocks Written", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"local_blks_written"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "tempBlksRead", Tooltip: "Temp Blocks Read", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummarySum}, sources: []string{"temp_blks_read"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "tempBlksWritten", Tooltip: "Temp Blocks Written", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummarySum}, sources: []string{"temp_blks_written"}, agg: aggSum, IsSortOption: true, SortLabel: "Temp Blocks Written"},

	// Block I/O time (requires track_io_timing; PostgreSQL 17 renamed blk_*_time to shared_blk_*_time)
	{ColumnMeta: funcapi.ColumnMeta{Name: "blkReadTime", Tooltip: "Block Read Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummarySum}, sources: []string{"shared_blk_read_time", "blk_read_time"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "blkWriteTime", Tooltip: "Block Write Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummarySum}, sources: []string{"shared_blk_write_time", "blk_write_time"}, agg: aggSum},

	// WAL
	{ColumnMeta: funcapi.ColumnMeta{Name: "walRecords", Tooltip: "WAL Records", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"wal_records"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "walFpi", Tooltip: "WAL Full Page Images", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"wal_fpi"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "walBytes", Tooltip: "WAL Bytes", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"wal_bytes"}, agg: aggSum},

	// JIT
	{ColumnMeta: funcapi.ColumnMeta{Name: "jitFunctions", Tooltip: "JIT Functions", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"jit_functions"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "jitGenerationTime", Tooltip: "JIT Generation Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"jit_generation_time"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "jitInliningCount", Tooltip: "JIT Inlining Count", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"jit_inlining_count"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "jitInliningTime", Tooltip: "JIT Inlining Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"jit_inlining_time"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "jitOptimizationCount", Tooltip: "JIT Optimization Count", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"jit_optimization_count"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "jitOptimizationTime", Tooltip: "JIT Optimization Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"jit_optimization_time"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "jitEmissionCount", Tooltip: "JIT Emission Count", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"jit_emission_count"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "jitEmissionTime", Tooltip: "JIT Emission Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"jit_emission_time"}, agg: aggSum},

	// Temp file I/O time
	{ColumnMeta: funcapi.ColumnMeta{Name: "tempBlkReadTime", Tooltip: "Temp Block Read Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"temp_blk_read_time"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "tempBlkWriteTime", Tooltip: "Temp Block Write Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"temp_blk_write_time"}, agg: aggSum},

	// pg_stat_monitor
	{ColumnMeta: funcapi.ColumnMeta{Name: "applicationName", Tooltip: "Application Name", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: true, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect}, sources: []string{"application_name"}, agg: aggKey},
	{ColumnMeta: funcapi.ColumnMeta{Name: "clientIp", Tooltip: "Client IP Address", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect}, sources: []string{"client_ip"}, agg: aggKey, format: "%s::pg_catalog.text"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "cmdType", Tooltip: "Query Type", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: true, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect, Visualization: funcapi.FieldVisualPill}, sources: []string{"cmd_type_text"}, agg: aggLatest},
	{ColumnMeta: funcapi.ColumnMeta{Name: "comments", Tooltip: "Query Comments", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: false}, sources: []string{"comments"}, agg: aggLatestNonEmpty},
	{ColumnMeta: funcapi.ColumnMeta{Name: "relations", Tooltip: "Involved Tables", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: false}, sources: []string{"relations"}, agg: aggLatest, format: "pg_catalog.array_to_string(%s, ', ')"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "cpuUserTime", Tooltip: "User CPU Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"cpu_user_time"}, agg: aggSum, IsSortOption: true, SortLabel: "User CPU Time"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "cpuSysTime", Tooltip: "System CPU Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"cpu_sys_time"}, agg: aggSum, IsSortOption: true, SortLabel: "System CPU Time"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "elevel", Tooltip: "Error Level", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryMax}, sources: []string{"elevel"}, agg: aggErrorLevel},
	{ColumnMeta: funcapi.ColumnMeta{Name: "sqlcode", Tooltip: "SQL Error Code", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: false, Filter: funcapi.FieldFilterMultiselect}, sources: []string{"sqlcode"}, agg: aggLatestError},
	{ColumnMeta: funcapi.ColumnMeta{Name: "message", Tooltip: "Error Message", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: false, FullWidth: true}, sources: []string{"message"}, agg: aggLatestError},
	{ColumnMeta: funcapi.ColumnMeta{Name: "toplevel", Tooltip: "Top-level Statement", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: false, Filter: funcapi.FieldFilterMultiselect}, sources: []string{"toplevel"}, agg: aggKey, format: "%s::pg_catalog.text"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "bucketStartTime", Tooltip: "Oldest Bucket Start Time", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortDescending, Sortable: true, Visible: false}, sources: []string{"bucket_start_time"}, agg: aggOldestBucket},
}

// pgChartGroupDefs defines chart groupings for columns. These are applied at runtime via decoratePgColumns.
var pgChartGroupDefs = []struct {
	key          string
	title        string
	columns      []string
	defaultChart bool
}{
	{key: "Calls", title: "Number of Calls", columns: []string{"calls"}, defaultChart: true},
	{key: "Time", title: "Execution Time", columns: []string{"totalTime", "meanTime", "minTime", "maxTime", "stddevTime"}, defaultChart: true},
	{key: "PlanTime", title: "Planning Time", columns: []string{"totalPlanTime", "meanPlanTime", "minPlanTime", "maxPlanTime", "stddevPlanTime"}},
	{key: "Plans", title: "Plans", columns: []string{"plans"}},
	{key: "Rows", title: "Rows Returned", columns: []string{"rows"}},
	{key: "SharedBlocks", title: "Shared Blocks", columns: []string{"sharedBlksHit", "sharedBlksRead", "sharedBlksDirtied", "sharedBlksWritten"}},
	{key: "LocalBlocks", title: "Local Blocks", columns: []string{"localBlksHit", "localBlksRead", "localBlksDirtied", "localBlksWritten"}},
	{key: "TempBlocks", title: "Temp Blocks", columns: []string{"tempBlksRead", "tempBlksWritten"}},
	{key: "IOTime", title: "Block I/O Time", columns: []string{"blkReadTime", "blkWriteTime"}},
	{key: "WALRecords", title: "WAL Records", columns: []string{"walRecords", "walFpi"}},
	{key: "WALBytes", title: "WAL Bytes", columns: []string{"walBytes"}},
	{key: "JITCounts", title: "JIT Counts", columns: []string{"jitFunctions", "jitInliningCount", "jitOptimizationCount", "jitEmissionCount"}},
	{key: "JITTime", title: "JIT Time", columns: []string{"jitGenerationTime", "jitInliningTime", "jitOptimizationTime", "jitEmissionTime"}},
	{key: "TempIOTime", title: "Temp Block I/O Time", columns: []string{"tempBlkReadTime", "tempBlkWriteTime"}},
	// pg_stat_monitor-specific chart groups
	{key: "CPUTime", title: "CPU Time", columns: []string{"cpuUserTime", "cpuSysTime"}},
	{key: "Errors", title: "Error Info", columns: []string{"elevel", "sqlcode", "message"}},
}

// pgLabelColumnIDs defines which columns are available for group-by.
var pgLabelColumnIDs = map[string]bool{
	"database":        true,
	"user":            true,
	"applicationName": true, // pg_stat_monitor only
	"cmdType":         true, // pg_stat_monitor only
}

const pgPrimaryLabelID = "database"

func topQueriesFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:           topQueriesMethodID,
		Name:         "Top Queries",
		UpdateEvery:  10,
		Help:         "Top SQL queries from pg_stat_statements",
		RequireCloud: true,
		RequiredParams: []funcapi.ParamConfig{
			{
				ID:         paramSort,
				Name:       "Filter By",
				Help:       "Select the primary sort column",
				Selection:  funcapi.ParamSelect,
				Options:    buildPgSortOptions(),
				UniqueView: true,
			},
		},
	}
}

// Compile-time interface check.
var _ funcapi.MethodHandler = (*funcTopQueries)(nil)

// funcTopQueries handles the "top-queries" function for PostgreSQL.
type funcTopQueries struct {
	router *router
}

func newFuncTopQueries(r *router) *funcTopQueries {
	return &funcTopQueries{router: r}
}

// MethodParams returns the sort options of the installed statistics view, detecting the view on first use within
// the request's deadline (router.MethodTimeout). When detection fails it returns nil, so the declared options apply:
// Handle detects again and reports why, at once when the deadline has passed.
func (f *funcTopQueries) MethodParams(ctx context.Context, _ string) ([]funcapi.ParamConfig, error) {
	if f.router.cfg.Functions.TopQueries.Disabled {
		return nil, fmt.Errorf("top-queries function disabled in configuration")
	}
	cols, err := availableTopQueriesColumns(f.router.detectedQueryStats())
	if err != nil {
		if cols, err = f.detectColumns(ctx); err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				// The controller answers 504 with this error: name the option that sets the timeout.
				return nil, errors.New(f.router.cfg.topQueriesTimeout().String())
			}
			// The declared options apply; Handle detects the view again and reports why it cannot be used.
			return nil, nil
		}
	}
	sortParam, _ := f.topQueriesSortParam(cols)
	return []funcapi.ParamConfig{sortParam}, nil
}

// detectColumns detects the statistics view and returns its Top Queries columns, caching what it detects.
func (f *funcTopQueries) detectColumns(ctx context.Context) ([]pgColumn, error) {
	conn, resp := f.router.conn(ctx, f.router.cfg.topQueriesTimeout())
	if resp != nil {
		return nil, errors.New(resp.Message)
	}
	defer func() { _ = conn.Close() }()
	src, err := f.router.queryStatsSource(ctx, conn)
	if err != nil {
		return nil, err
	}
	if !src.found() {
		return nil, errors.New("no query statistics extension is installed")
	}
	view, err := f.router.queryStatsColumns(ctx, conn, src)
	if err != nil {
		return nil, err
	}
	cols, err := availableTopQueriesColumns(src, view)
	if err != nil {
		// As in Handle: detect the view again next time, so that granting SELECT on it takes effect at once.
		f.router.forgetQueryStats()
	}
	return cols, err
}

// Handle implements funcapi.MethodHandler.
func (f *funcTopQueries) Handle(ctx context.Context, method string, params funcapi.ResolvedParams) *funcapi.FunctionResponse {
	if f.router.cfg.Functions.TopQueries.Disabled {
		return funcapi.UnavailableResponse("top-queries function has been disabled in configuration")
	}
	timeout := f.router.cfg.topQueriesTimeout()
	conn, resp := f.router.conn(ctx, timeout)
	if resp != nil {
		return resp
	}
	defer func() { _ = conn.Close() }()
	return f.collectTopQueries(ctx, conn, timeout, params.Column(paramSort))
}

// buildPgSortOptions builds sort options from pgAllColumns.
func buildPgSortOptions() []funcapi.ParamOption {
	var opts []funcapi.ParamOption
	sortDir := funcapi.FieldSortDescending
	for _, col := range pgAllColumns {
		if col.IsSortOption {
			opts = append(opts, funcapi.ParamOption{
				ID:      col.Name,
				Column:  col.Name,
				Name:    "Top queries by " + col.SortLabel,
				Default: col.IsDefaultSort,
				Sort:    &sortDir,
			})
		}
	}
	return opts
}

// collectTopQueries returns one row per statement identity from pg_stat_monitor or pg_stat_statements.
func (f *funcTopQueries) collectTopQueries(ctx context.Context, db Queryer, timeout functionTimeout, sortColumn string) *funcapi.FunctionResponse {
	src, err := f.router.queryStatsSource(ctx, db)
	if err != nil {
		return timeout.queryError(ctx, err, "failed to detect query stats source")
	}
	if !src.found() {
		return noQueryStatsResponse()
	}

	view, err := f.router.queryStatsColumns(ctx, db, src)
	if err != nil {
		return timeout.queryError(ctx, err, "failed to detect available columns")
	}
	cols, err := availableTopQueriesColumns(src, view)
	if err != nil {
		// The view is unreadable or gone. Detect it again on the next request, so that granting SELECT on it, or
		// installing the other extension, takes effect without restarting the job.
		f.router.forgetQueryStats()
		return funcapi.InternalErrorResponse("%v", err)
	}

	sortCol := resolveSortColumn(sortColumn, cols)
	if sortColumn != "" && sortCol != sortColumn {
		// The request was validated against the declared options because MethodParams could not detect the view.
		return funcapi.ErrorResponse(400, "parameter %q option %q is not supported by %s", paramSort, sortColumn, src.name)
	}
	query := buildTopQueriesSQL(src, view, cols, sortCol, f.router.cfg.topQueriesLimit())
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		if detectionOutdated(err) {
			f.router.forgetQueryStats()
		}
		return timeout.queryError(ctx, err, "query failed")
	}
	defer func() { _ = rows.Close() }()

	data, err := f.scanDynamicRows(rows, cols)
	if err != nil {
		return timeout.queryError(ctx, err, "query failed")
	}
	if err := rows.Err(); err != nil {
		return timeout.queryError(ctx, err, "rows iteration error")
	}

	sortParam, _ := f.topQueriesSortParam(cols)
	cs := pgColumnSet(decoratePgColumns(cols))

	helpMsg := "Top SQL queries from pg_stat_statements"
	if src.name == queryStatsSourcePgStatMonitor {
		helpMsg = "Top SQL queries from pg_stat_monitor (includes application, client IP, CPU time, and error info)"
	}

	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              helpMsg,
		Columns:           cs.BuildColumns(),
		Data:              data,
		DefaultSortColumn: resolveSortColumn("", cols),
		RequiredParams:    []funcapi.ParamConfig{sortParam},
		ChartingConfig:    cs.BuildCharting(),
	}
}

// noQueryStatsResponse says how to install a query statistics extension.
func noQueryStatsResponse() *funcapi.FunctionResponse {
	return funcapi.UnavailableResponse("No query statistics extension is installed in this database. " +
		"Install pg_stat_monitor (recommended) or pg_stat_statements:\n\n" +
		"For pg_stat_monitor:\n" +
		"  ALTER SYSTEM SET shared_preload_libraries = 'pg_stat_monitor';\n" +
		"  -- restart PostgreSQL\n" +
		"  CREATE EXTENSION pg_stat_monitor;\n\n" +
		"For pg_stat_statements:\n" +
		"  ALTER SYSTEM SET shared_preload_libraries = 'pg_stat_statements';\n" +
		"  -- restart PostgreSQL\n" +
		"  CREATE EXTENSION pg_stat_statements;")
}

// decoratePgColumns adds label and chart metadata to columns for ColumnSet builders.
func decoratePgColumns(cols []pgColumn) []pgColumn {
	out := make([]pgColumn, len(cols))
	index := make(map[string]int, len(cols))
	for i, col := range cols {
		out[i] = col
		index[col.Name] = i
	}

	// Mark groupby columns
	for i := range out {
		if pgLabelColumnIDs[out[i].Name] {
			out[i].GroupBy = &funcapi.GroupByOptions{
				IsDefault: out[i].Name == pgPrimaryLabelID,
			}
		}
	}

	// Mark chart columns
	for _, group := range pgChartGroupDefs {
		for _, key := range group.columns {
			idx, ok := index[key]
			if !ok {
				continue
			}
			out[idx].Chart = &funcapi.ChartOptions{
				Group:     group.key,
				Title:     group.title,
				IsDefault: group.defaultChart,
			}
		}
	}

	return out
}

// availableTopQueriesColumns returns the columns the source view can provide, with their view columns resolved.
func availableTopQueriesColumns(src queryStatsSource, view map[string]bool) ([]pgColumn, error) {
	// information_schema lists only the columns the user holds a privilege on, so a view without any column or
	// without any statistics column is one the user cannot read.
	unreadable := func() error {
		return fmt.Errorf("the monitoring user cannot read %s: grant it SELECT on that view",
			pgx.Identifier{src.schema, string(src.name)}.Sanitize())
	}
	if len(view) == 0 {
		return nil, unreadable()
	}
	if databaseKey(view) == "" || !view["userid"] {
		return nil, fmt.Errorf("%s has no database and user columns", src.name)
	}
	firstAvailable := func(candidates []string) string {
		for _, name := range candidates {
			if view[name] {
				return name
			}
		}
		return ""
	}
	resolved := make(map[string]string) // column Name -> view column
	for _, col := range pgAllColumns {
		if len(col.sources) > 0 {
			resolved[col.Name] = firstAvailable(col.sources)
		}
	}

	var cols []pgColumn
	for _, col := range pgAllColumns {
		if len(col.sources) > 0 {
			if col.src = firstAvailable(col.sources); col.src == "" {
				continue
			}
		}
		if col.count != "" {
			if col.countSrc = resolved[col.count]; col.countSrc == "" {
				continue
			}
		}
		if col.total != "" {
			if col.totalSrc = resolved[col.total]; col.totalSrc == "" {
				continue
			}
		}
		if (col.agg == aggErrorLevel || col.agg == aggLatestError) && !view["elevel"] {
			continue
		}
		cols = append(cols, col)
	}
	if resolveSortColumn("", cols) == "" {
		return nil, unreadable()
	}
	return cols, nil
}

// resolveSortColumn returns the requested sort option when available, else the default one.
func resolveSortColumn(requested string, cols []pgColumn) string {
	var fallback string
	for _, col := range cols {
		if !col.IsSortOption {
			continue
		}
		if col.Name == requested {
			return col.Name
		}
		if fallback == "" || col.IsDefaultSort {
			fallback = col.Name
		}
	}
	return fallback
}

// buildTopQueriesSQL returns the statements with the largest sortCol values.
func buildTopQueriesSQL(src queryStatsSource, view map[string]bool, cols []pgColumn, sortCol string, limit int) string {
	return statementsSQL(src, view, cols) + fmt.Sprintf("ORDER BY q.\"%s\" DESC NULLS LAST\nLIMIT %d\n", sortCol, limit)
}

// statementsSQL aggregates the view rows per statement identity, then resolves database and user names; the inner
// query is aliased q. Top Queries runs in autocommit, including through statement poolers, so the SQL
// qualifies its built-in functions, types and operators independently of the connection's search_path. The catalogs are LEFT JOINed: statements of NOLOGIN roles (reached through SET ROLE) and of
// dropped objects keep their rows. Every column name comes from pgAllColumns and the view's own column list, never
// from a request.
func statementsSQL(src queryStatsSource, view map[string]bool, cols []pgColumn) string {
	keys := identityKeys(view)
	dbKey, dbCatalogColumn := keys[0], "oid"
	if dbKey == "datname" {
		dbCatalogColumn = "datname"
	}

	var inner, outer, rowID, groupBy []string
	for _, key := range keys {
		inner = append(inner, fmt.Sprintf("s.%s AS k_%s", key, key))
		groupBy = append(groupBy, "s."+key)
		rowID = append(rowID, "q.k_"+key)
	}
	for _, col := range cols {
		switch col.agg {
		case aggRowID:
			outer = append(outer, fmt.Sprintf(`pg_catalog.json_build_array(%s)::pg_catalog.text AS "%s"`, strings.Join(rowID, ", "), col.Name))
		case aggKey:
			outer = append(outer, fmt.Sprintf(`%s AS "%s"`, col.wrap("q.k_"+col.src), col.Name))
		case aggCatalog:
			outer = append(outer, fmt.Sprintf(`%s AS "%s"`, col.expr, col.Name))
		default:
			inner = append(inner, fmt.Sprintf(`%s AS "%s"`, aggregateExpr(col, view), col.Name))
			outer = append(outer, fmt.Sprintf(`q."%s"`, col.Name))
		}
	}

	return fmt.Sprintf(`
SELECT %s
FROM (
  SELECT %s
  FROM %s s
  GROUP BY %s
) q
LEFT JOIN pg_catalog.pg_database d ON d.%s OPERATOR(pg_catalog.=) q.k_%s
LEFT JOIN pg_catalog.pg_roles r ON r.oid OPERATOR(pg_catalog.=) q.k_userid
`,
		strings.Join(outer, ", "),
		strings.Join(inner, ", "),
		pgx.Identifier{src.schema, string(src.name)}.Sanitize(),
		strings.Join(groupBy, ", "),
		dbCatalogColumn, dbKey,
	)
}

// aggregateExpr returns the aggregate of a column over the view rows (alias s) of one statement identity.
func aggregateExpr(col pgColumn, view map[string]bool) string {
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
		return latestExpr(value, "", view)
	case aggLatestNonEmpty:
		return latestExpr(value, value+" OPERATOR(pg_catalog.<>) ''", view)
	case aggErrorLevel:
		return fmt.Sprintf("COALESCE(%s, 0)", latestExpr(value, errored, view))
	case aggLatestError:
		return latestExpr(value, errored, view)
	case aggOldestBucket:
		return fmt.Sprintf("pg_catalog.min(%s)::pg_catalog.text", value)
	default:
		panic(fmt.Sprintf("column %s: aggregate %d has no view expression", col.Name, col.agg))
	}
}

// latestExpr picks the value of the most recent bucket among the rows matching filter. Without buckets
// (pg_stat_statements) the rows of one identity carry one statement, so any value will do.
func latestExpr(value, filter string, view map[string]bool) string {
	var where string
	if filter != "" {
		where = " FILTER (WHERE " + filter + ")"
	}
	if !view[bucketColumn] {
		return fmt.Sprintf("pg_catalog.max(%s)%s", value, where)
	}
	return fmt.Sprintf("(pg_catalog.array_agg(%s ORDER BY s.%s DESC)%s)[1]", value, bucketColumn, where)
}

// scanDynamicRows scans rows into the data array based on column types.
// Uses sql.Null* types to handle NULL values safely.
func (f *funcTopQueries) scanDynamicRows(rows dbRows, cols []pgColumn) ([][]any, error) {
	specs := make([]sqlquery.ScanColumnSpec, len(cols))
	for i, col := range cols {
		specs[i] = pgTopQueriesScanSpec(col)
	}

	data, err := sqlquery.ScanTypedRows(rows, specs)
	if err != nil {
		return nil, fmt.Errorf("row scan failed: %v", err)
	}
	return data, nil
}

func pgTopQueriesScanSpec(col pgColumn) sqlquery.ScanColumnSpec {
	spec := sqlquery.ScanColumnSpec{}
	switch col.Type {
	case funcapi.FieldTypeString:
		spec.Type = sqlquery.ScanValueString
		if col.Name == "query" {
			spec.Transform = func(v any) any {
				s, _ := v.(string)
				return strmutil.TruncateText(s, maxQueryTextLength)
			}
		}
	case funcapi.FieldTypeInteger:
		spec.Type = sqlquery.ScanValueInteger
	case funcapi.FieldTypeFloat, funcapi.FieldTypeDuration:
		spec.Type = sqlquery.ScanValueFloat
	default:
		spec.Type = sqlquery.ScanValueString
	}
	return spec
}

// buildDynamicSortOptions builds sort options from available columns.
// Returns only sort options for columns that actually exist in the database.
func (f *funcTopQueries) buildDynamicSortOptions(cols []pgColumn) []funcapi.ParamOption {
	var sortOpts []funcapi.ParamOption
	seen := make(map[string]bool)
	sortDir := funcapi.FieldSortDescending

	for _, col := range cols {
		if col.IsSortOption && !seen[col.Name] {
			seen[col.Name] = true
			sortOpts = append(sortOpts, funcapi.ParamOption{
				ID:      col.Name,
				Column:  col.Name,
				Name:    col.SortLabel,
				Default: col.IsDefaultSort,
				Sort:    &sortDir,
			})
		}
	}
	return sortOpts
}

func (f *funcTopQueries) topQueriesSortParam(queryCols []pgColumn) (funcapi.ParamConfig, []funcapi.ParamOption) {
	sortOptions := f.buildDynamicSortOptions(queryCols)
	sortParam := funcapi.ParamConfig{
		ID:         paramSort,
		Name:       "Filter By",
		Help:       "Select the primary sort column",
		Selection:  funcapi.ParamSelect,
		Options:    sortOptions,
		UniqueView: true,
	}
	return sortParam, sortOptions
}

// Cleanup implements funcapi.MethodHandler.
func (f *funcTopQueries) Cleanup(ctx context.Context) {}

// dbRows interface for testing
type dbRows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}
