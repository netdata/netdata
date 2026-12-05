// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPgMethods(t *testing.T) {
	methods := Methods()

	require := assert.New(t)
	require.Len(methods, 3)
	require.Equal("top-queries", methods[0].ID)
	require.Equal("Top Queries", methods[0].Name)
	require.NotEmpty(methods[0].RequiredParams)
	require.Equal("running-queries", methods[1].ID)
	require.Equal("Running Queries", methods[1].Name)
	require.Equal("query-plan", methods[2].ID)
	require.Equal("Query Plan", methods[2].Name)

	// Verify at least one default sort option exists
	var sortParam *funcapi.ParamConfig
	for i := range methods[0].RequiredParams {
		if methods[0].RequiredParams[i].ID == "__sort" {
			sortParam = &methods[0].RequiredParams[i]
			break
		}
	}
	require.NotNil(sortParam, "expected __sort required param")
	require.NotEmpty(sortParam.Options)

	hasDefault := false
	for _, opt := range sortParam.Options {
		if opt.Default {
			hasDefault = true
			require.Equal("totalTime", opt.ID) // camelCase for UI
			break
		}
	}
	require.True(hasDefault, "should have a default sort option")
}

func TestPgAllColumns_HasRequiredColumns(t *testing.T) {
	// Verify all required base columns are defined
	requiredIDs := []string{
		"queryid", "query", "database", "user", "calls",
		"totalTime", "meanTime", "minTime", "maxTime",
		"rows", "sharedBlksHit", "sharedBlksRead", "tempBlksWritten",
	}

	cs := pgColumnSet(pgAllColumns)

	for _, id := range requiredIDs {
		assert.True(t, cs.ContainsColumn(id), "column %s should be defined in pgAllColumns", id)
	}
}

func TestPgAllColumns_HasValidMetadata(t *testing.T) {
	for _, col := range pgAllColumns {
		// Every column must have an ID
		assert.NotEmpty(t, col.Name, "column must have Name")

		// Every column must have a display name (tooltip)
		assert.NotEmpty(t, col.Tooltip, "column %s must have Tooltip", col.Name)

		// Every column must have a data type
		assert.NotEqual(t, funcapi.FieldTypeNone, col.Type, "column %s must have Type", col.Name)

		// Duration columns must have units
		if col.Type == funcapi.FieldTypeDuration {
			assert.NotEmpty(t, col.Units, "duration column %s must have Units", col.Name)
		}

		// Sort options must have labels
		if col.IsSortOption {
			assert.NotEmpty(t, col.SortLabel, "sort option column %s must have SortLabel", col.Name)
		}
	}
}

func TestPgColumnSet_BuildColumns(t *testing.T) {
	cols := []pgColumn{
		{ColumnMeta: funcapi.ColumnMeta{Name: "queryid", Tooltip: "Query ID", Type: funcapi.FieldTypeString, Visible: false, UniqueKey: true, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect, Sortable: true}},
		{ColumnMeta: funcapi.ColumnMeta{Name: "query", Tooltip: "Query", Type: funcapi.FieldTypeString, Visible: true, Sticky: true, FullWidth: true, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect, Sortable: true}},
		{ColumnMeta: funcapi.ColumnMeta{Name: "totalTime", Tooltip: "Total Time", Type: funcapi.FieldTypeDuration, Units: "seconds", Visible: true, Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummarySum, Filter: funcapi.FieldFilterRange, Sortable: true}},
	}

	cs := pgColumnSet(cols)
	columns := cs.BuildColumns()

	// Verify column count
	assert.Len(t, columns, 3)

	// Verify queryid column
	queryidCol := columns["queryid"].(map[string]any)
	assert.Equal(t, "Query ID", queryidCol["name"])
	assert.Equal(t, "string", queryidCol["type"])
	assert.True(t, queryidCol["unique_key"].(bool))
	assert.False(t, queryidCol["visible"].(bool))
	assert.Equal(t, 0, queryidCol["index"])

	// Verify query column
	queryCol := columns["query"].(map[string]any)
	assert.Equal(t, "Query", queryCol["name"])
	assert.True(t, queryCol["sticky"].(bool))
	assert.True(t, queryCol["full_width"].(bool))
	assert.Equal(t, 1, queryCol["index"])

	// Verify totalTime column
	totalTimeCol := columns["totalTime"].(map[string]any)
	assert.Equal(t, "Total Time", totalTimeCol["name"])
	assert.Equal(t, "duration", totalTimeCol["type"])
	assert.Equal(t, "seconds", totalTimeCol["units"])
	assert.Equal(t, "bar", totalTimeCol["visualization"]) // duration uses bar
	assert.Equal(t, 2, totalTimeCol["index"])
}

// Test that method config sort options have valid column references
func TestPgMethods_SortOptionsHaveLabels(t *testing.T) {
	methods := Methods()

	for _, method := range methods {
		var sortParam *funcapi.ParamConfig
		for i := range method.RequiredParams {
			if method.RequiredParams[i].ID == "__sort" {
				sortParam = &method.RequiredParams[i]
				break
			}
		}
		if sortParam == nil {
			continue // Some methods may not have sort params
		}
		for _, opt := range sortParam.Options {
			assert.NotEmpty(t, opt.ID, "sort option must have ID")
			assert.NotEmpty(t, opt.Name, "sort option %s must have Name", opt.ID)
			// Top-queries uses "Top queries by X", running-queries uses plain labels
			if method.ID == "top-queries" {
				assert.Contains(t, opt.Name, "Top queries by", "label should have standard prefix for top-queries")
			}
		}
	}
}

// View columns as information_schema lists them.
var (
	pgssColumns17 = viewColumns("userid dbid queryid query calls total_time min_time max_time mean_time stddev_time " +
		"rows shared_blks_hit shared_blks_read shared_blks_dirtied shared_blks_written local_blks_hit local_blks_read " +
		"local_blks_dirtied local_blks_written temp_blks_read temp_blks_written blk_read_time blk_write_time")
	pgssColumns18 = viewColumns("userid dbid queryid query plans total_plan_time min_plan_time max_plan_time " +
		"mean_plan_time stddev_plan_time calls total_exec_time min_exec_time max_exec_time mean_exec_time " +
		"stddev_exec_time rows shared_blks_hit shared_blks_read shared_blks_dirtied shared_blks_written local_blks_hit " +
		"local_blks_read local_blks_dirtied local_blks_written temp_blks_read temp_blks_written blk_read_time " +
		"blk_write_time wal_records wal_fpi wal_bytes")
	pgssColumns111 = viewColumns("userid dbid toplevel queryid query plans total_plan_time min_plan_time " +
		"max_plan_time mean_plan_time stddev_plan_time calls total_exec_time min_exec_time max_exec_time " +
		"mean_exec_time stddev_exec_time rows shared_blks_hit shared_blks_read shared_blks_dirtied shared_blks_written " +
		"local_blks_hit local_blks_read local_blks_dirtied local_blks_written temp_blks_read temp_blks_written " +
		"shared_blk_read_time shared_blk_write_time local_blk_read_time local_blk_write_time temp_blk_read_time " +
		"temp_blk_write_time wal_records wal_fpi wal_bytes jit_functions jit_generation_time jit_inlining_count " +
		"jit_inlining_time jit_optimization_count jit_optimization_time jit_emission_count jit_emission_time " +
		"jit_deform_count jit_deform_time stats_since minmax_stats_since")
	pgsmColumns11 = viewColumns("bucket bucket_start_time userid datname client_ip queryid toplevel top_queryid " +
		"query comments planid query_plan top_query application_name relations cmd_type cmd_type_text elevel sqlcode " +
		"message calls total_exec_time min_exec_time max_exec_time mean_exec_time stddev_exec_time rows_retrieved " +
		"plans_calls total_plan_time min_plan_time max_plan_time mean_plan_time stddev_plan_time shared_blks_hit " +
		"shared_blks_read shared_blks_dirtied shared_blks_written local_blks_hit local_blks_read local_blks_dirtied " +
		"local_blks_written temp_blks_read temp_blks_written blk_read_time blk_write_time resp_calls cpu_user_time " +
		"cpu_sys_time wal_records wal_fpi wal_bytes state_code state")
	pgsmColumns24 = viewColumns("bucket bucket_start_time userid username dbid datname client_ip pgsm_query_id " +
		"queryid toplevel top_queryid query comments planid query_plan top_query application_name relations cmd_type " +
		"cmd_type_text elevel sqlcode message calls total_exec_time min_exec_time max_exec_time mean_exec_time " +
		"stddev_exec_time rows shared_blks_hit shared_blks_read shared_blks_dirtied shared_blks_written local_blks_hit " +
		"local_blks_read local_blks_dirtied local_blks_written temp_blks_read temp_blks_written shared_blk_read_time " +
		"shared_blk_write_time local_blk_read_time local_blk_write_time temp_blk_read_time temp_blk_write_time " +
		"resp_calls cpu_user_time cpu_sys_time wal_records wal_fpi wal_bytes bucket_done plans total_plan_time " +
		"min_plan_time max_plan_time mean_plan_time stddev_plan_time jit_functions jit_generation_time " +
		"jit_inlining_count jit_inlining_time jit_optimization_count jit_optimization_time jit_emission_count " +
		"jit_emission_time jit_deform_count jit_deform_time stats_since minmax_stats_since")
)

var (
	pgssSource = queryStatsSource{name: queryStatsSourcePgStatStatements, schema: "extensions"}
	pgsmSource = queryStatsSource{name: queryStatsSourcePgStatMonitor, schema: "public"}
)

func viewColumns(names string) map[string]bool {
	cols := make(map[string]bool)
	for _, name := range strings.Fields(names) {
		cols[name] = true
	}
	return cols
}

func TestPgAllColumns_Derivation(t *testing.T) {
	names := make(map[string]bool)
	var uniqueKeys []string
	for _, col := range pgAllColumns {
		names[col.Name] = true
		if col.UniqueKey {
			uniqueKeys = append(uniqueKeys, col.Name)
		}
	}
	assert.Equal(t, []string{"rowId"}, uniqueKeys, "exactly one unique key column")

	for _, col := range pgAllColumns {
		switch col.agg {
		case aggRowID, aggCatalog:
			assert.Empty(t, col.sources, col.Name)
		case aggKey:
			require.Len(t, col.sources, 1, col.Name)
			assert.Contains(t, statementKeys, col.sources[0], "%s must come from the identity", col.Name)
		case aggMean:
			assert.Empty(t, col.sources, col.Name)
			assert.True(t, names[col.total], "%s: unknown total %q", col.Name, col.total)
			assert.True(t, names[col.count], "%s: unknown count %q", col.Name, col.count)
		case aggStddev:
			assert.True(t, names[col.total], "%s: unknown total %q", col.Name, col.total)
			assert.True(t, names[col.count], "%s: unknown count %q", col.Name, col.count)
			assert.NotEmpty(t, col.sources, col.Name)
		case aggMin, aggMax:
			assert.True(t, names[col.count], "%s: unknown count %q", col.Name, col.count)
			assert.NotEmpty(t, col.sources, col.Name)
		default:
			assert.NotEmpty(t, col.sources, col.Name)
		}
	}
}

func TestAvailableTopQueriesColumns(t *testing.T) {
	tests := map[string]struct {
		src       queryStatsSource
		view      map[string]bool
		want      map[string]string // column Name -> resolved view column ("" when derived)
		absent    []string
		wantErr   bool
		wantInErr string
	}{
		"pg_stat_statements 1.7 (PostgreSQL 12)": {
			src:  pgssSource,
			view: pgssColumns17,
			want: map[string]string{
				"rowId": "", "queryid": "queryid", "totalTime": "total_time", "meanTime": "", "minTime": "min_time",
				"stddevTime": "stddev_time", "blkReadTime": "blk_read_time", "blkWriteTime": "blk_write_time",
			},
			absent: []string{"toplevel", "plans", "meanPlanTime", "walBytes", "applicationName", "elevel", "bucketStartTime"},
		},
		"pg_stat_statements 1.8 (PostgreSQL 13)": {
			src:    pgssSource,
			view:   pgssColumns18,
			want:   map[string]string{"totalTime": "total_exec_time", "meanPlanTime": "", "blkReadTime": "blk_read_time"},
			absent: []string{"toplevel", "jitFunctions", "tempBlkReadTime"},
		},
		"pg_stat_statements 1.11 (PostgreSQL 17)": {
			src:  pgssSource,
			view: pgssColumns111,
			want: map[string]string{
				"toplevel": "toplevel", "totalTime": "total_exec_time", "blkReadTime": "shared_blk_read_time",
				"blkWriteTime": "shared_blk_write_time", "tempBlkReadTime": "temp_blk_read_time",
			},
			absent: []string{"applicationName", "clientIp", "cmdType", "elevel", "sqlcode", "message", "bucketStartTime"},
		},
		"pg_stat_monitor 2.4": {
			src:  pgsmSource,
			view: pgsmColumns24,
			want: map[string]string{
				"applicationName": "application_name", "clientIp": "client_ip", "elevel": "elevel", "message": "message",
				"bucketStartTime": "bucket_start_time", "blkReadTime": "shared_blk_read_time", "cpuUserTime": "cpu_user_time",
			},
		},
		"pg_stat_monitor 1.1 (no dbid, renamed counters)": {
			src:  pgsmSource,
			view: pgsmColumns11,
			want: map[string]string{
				"rows": "rows_retrieved", "plans": "plans_calls", "meanPlanTime": "", "minPlanTime": "min_plan_time",
				"blkReadTime": "blk_read_time", "applicationName": "application_name", "bucketStartTime": "bucket_start_time",
			},
		},
		"view not readable by the monitoring user": {
			src:       pgssSource,
			view:      map[string]bool{},
			wantErr:   true,
			wantInErr: `cannot read "extensions"."pg_stat_statements"`,
		},
		"only identity columns readable by the monitoring user": {
			// A column-level GRANT that leaves out every statistics column.
			src:       pgssSource,
			view:      viewColumns("dbid userid queryid query toplevel"),
			wantErr:   true,
			wantInErr: `cannot read "extensions"."pg_stat_statements"`,
		},
		"view without identity columns": {
			src:     pgssSource,
			view:    viewColumns("queryid query calls total_exec_time"),
			wantErr: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cols, err := availableTopQueriesColumns(tc.src, tc.view)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantInErr)
				return
			}
			require.NoError(t, err)
			got := make(map[string]string, len(cols))
			for _, col := range cols {
				got[col.Name] = col.src
				if col.agg == aggMean || col.agg == aggStddev {
					assert.True(t, tc.view[col.totalSrc], "%s: total %q not in the view", col.Name, col.totalSrc)
				}
			}
			for name, src := range tc.want {
				if assert.Contains(t, got, name) {
					assert.Equal(t, src, got[name], name)
				}
			}
			for _, name := range tc.absent {
				assert.NotContains(t, got, name)
			}
		})
	}
}

func TestBuildTopQueriesSQL(t *testing.T) {
	tests := map[string]struct {
		src         queryStatsSource
		view        map[string]bool
		sort        string
		contains    []string
		notContains []string
	}{
		"pg_stat_statements groups by its key and keeps NOLOGIN roles": {
			src:  pgssSource,
			view: pgssColumns111,
			sort: "calls",
			contains: []string{
				`pg_catalog.json_build_array(q.k_dbid, q.k_userid, q.k_queryid, q.k_toplevel)::pg_catalog.text AS "rowId"`,
				`q.k_queryid::pg_catalog.text AS "queryid"`,
				`q.k_toplevel::pg_catalog.text AS "toplevel"`,
				`FROM "extensions"."pg_stat_statements" s`,
				"GROUP BY s.dbid, s.userid, s.queryid, s.toplevel\n",
				"LEFT JOIN pg_catalog.pg_database d ON d.oid OPERATOR(pg_catalog.=) q.k_dbid",
				"LEFT JOIN pg_catalog.pg_roles r ON r.oid OPERATOR(pg_catalog.=) q.k_userid",
				`pg_catalog.max(s.query) AS "query"`,
				`pg_catalog.sum(s.calls)::pg_catalog.int8 AS "calls"`,
				`pg_catalog.sum(s.total_exec_time)::pg_catalog.float8 AS "totalTime"`,
				`CASE WHEN pg_catalog.sum(s.calls) OPERATOR(pg_catalog.<>) 0 THEN pg_catalog.sum(s.total_exec_time) OPERATOR(pg_catalog./) pg_catalog.sum(s.calls)::pg_catalog.float8 END AS "meanTime"`,
				`pg_catalog.min(s.min_exec_time) FILTER (WHERE s.calls OPERATOR(pg_catalog.>) 0) AS "minTime"`,
				`pg_catalog.sum(s.shared_blk_read_time)::pg_catalog.float8 AS "blkReadTime"`,
				`ORDER BY q."calls" DESC NULLS LAST`,
				"LIMIT 7",
			},
			notContains: []string{"pg_user", "array_agg", "application_name"},
		},
		"pg_stat_monitor totals buckets per statement, application and client": {
			src:  pgsmSource,
			view: pgsmColumns24,
			sort: "totalTime",
			contains: []string{
				"GROUP BY s.dbid, s.userid, s.queryid, s.toplevel, s.application_name, s.client_ip\n",
				`FROM "public"."pg_stat_monitor" s`,
				`(pg_catalog.array_agg(s.query ORDER BY s.bucket_start_time DESC, s.query))[1] AS "query"`,
				`(pg_catalog.array_agg(s.comments ORDER BY s.bucket_start_time DESC, s.comments) FILTER (WHERE s.comments OPERATOR(pg_catalog.<>) ''))[1] AS "comments"`,
				`(pg_catalog.array_agg(pg_catalog.array_to_string(s.relations, ', ') ORDER BY s.bucket_start_time DESC, pg_catalog.array_to_string(s.relations, ', ')))[1] AS "relations"`,
				`COALESCE((pg_catalog.array_agg(s.elevel ORDER BY s.bucket_start_time DESC, s.elevel) FILTER (WHERE s.elevel OPERATOR(pg_catalog.>) 0))[1], 0) AS "elevel"`,
				`(pg_catalog.array_agg(s.message ORDER BY s.bucket_start_time DESC, s.message) FILTER (WHERE s.elevel OPERATOR(pg_catalog.>) 0))[1] AS "message"`,
				`pg_catalog.min(s.bucket_start_time)::pg_catalog.text AS "bucketStartTime"`,
				`q.k_client_ip::pg_catalog.text AS "clientIp"`,
				`ORDER BY q."totalTime" DESC NULLS LAST`,
			},
			notContains: []string{"pg_user", "s.planid", "s.bucket,", "s.datname", "WHERE s.cmd_type"},
		},
		"pg_stat_monitor 1.1 identifies the database by name": {
			src:  pgsmSource,
			view: pgsmColumns11,
			sort: "rows",
			contains: []string{
				`pg_catalog.json_build_array(q.k_datname, q.k_userid, q.k_queryid, q.k_toplevel, q.k_application_name, q.k_client_ip)::pg_catalog.text AS "rowId"`,
				"GROUP BY s.datname, s.userid, s.queryid, s.toplevel, s.application_name, s.client_ip\n",
				"LEFT JOIN pg_catalog.pg_database d ON d.datname OPERATOR(pg_catalog.=) q.k_datname",
				"LEFT JOIN pg_catalog.pg_roles r ON r.oid OPERATOR(pg_catalog.=) q.k_userid",
				`pg_catalog.sum(s.rows_retrieved)::pg_catalog.int8 AS "rows"`,
				`CASE WHEN pg_catalog.sum(s.plans_calls) OPERATOR(pg_catalog.<>) 0 THEN pg_catalog.sum(s.total_plan_time) OPERATOR(pg_catalog./) pg_catalog.sum(s.plans_calls)::pg_catalog.float8 END AS "meanPlanTime"`,
				`pg_catalog.min(s.min_plan_time) FILTER (WHERE s.plans_calls OPERATOR(pg_catalog.>) 0) AS "minPlanTime"`,
				`ORDER BY q."rows" DESC NULLS LAST`,
			},
			notContains: []string{"dbid", "s.plans >", "s.rows)"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cols, err := availableTopQueriesColumns(tc.src, tc.view)
			require.NoError(t, err)
			query := rankStatementsSQL(statementsSQL(tc.src, tc.view, cols, identityKeys(tc.view), ""), tc.sort, 7)
			for _, want := range tc.contains {
				assert.Contains(t, query, want)
			}
			for _, unwanted := range tc.notContains {
				assert.NotContains(t, query, unwanted)
			}
		})
	}
}

func TestResolveSortColumn(t *testing.T) {
	pgsm, err := availableTopQueriesColumns(pgsmSource, pgsmColumns24)
	require.NoError(t, err)
	pgss, err := availableTopQueriesColumns(pgssSource, pgssColumns17)
	require.NoError(t, err)

	tests := map[string]struct {
		cols      []pgColumn
		requested string
		want      string
	}{
		"sort option":                       {cols: pgss, requested: "calls", want: "calls"},
		"empty falls back to the default":   {cols: pgss, requested: "", want: "totalTime"},
		"non-option column is not accepted": {cols: pgss, requested: "query", want: "totalTime"},
		"injection attempt":                 {cols: pgss, requested: `calls" DESC; DROP TABLE x; --`, want: "totalTime"},
		"option the source lacks":           {cols: pgss, requested: "cpuUserTime", want: "totalTime"},
		"pg_stat_monitor option":            {cols: pgsm, requested: "cpuUserTime", want: "cpuUserTime"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, resolveSortColumn(tc.requested, tc.cols))
		})
	}
}

type testDeps struct {
	db           *sql.DB
	connect      func(ctx context.Context, database string) (PlanConn, error)
	planAllowed  func() bool
	usingMetrics bool
}

func (d testDeps) PlanConnAllowed() bool {
	return d.planAllowed == nil || d.planAllowed()
}

func (d testDeps) Conn(ctx context.Context) (*sql.Conn, bool, error) {
	if d.db == nil {
		return nil, false, ErrNotReady
	}
	conn, err := d.db.Conn(ctx)
	return conn, d.usingMetrics, err
}

func (d testDeps) PrivateConn(ctx context.Context) (*sql.Conn, error) {
	if d.usingMetrics {
		return nil, ErrMetricsReserved
	}
	conn, _, err := d.Conn(ctx)
	return conn, err
}

func (d testDeps) ConnectDatabase(ctx context.Context, database string) (PlanConn, error) {
	if d.connect == nil {
		return nil, errors.New("no plan connection in this test")
	}
	return d.connect(ctx, database)
}

func newMockRouter(t *testing.T) (*router, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return newRouter(testDeps{db: db}, Config{Timeout: time.Second}), mock
}

const preferredStatsProviderPattern = `FROM pg_catalog\.pg_extension e .*ORDER BY \(e\.extname OPERATOR\(pg_catalog\.=\) 'pg_stat_monitor'\) DESC LIMIT 1`

func expectStatsSource(mock sqlmock.Sqlmock, src queryStatsSource) {
	rows := sqlmock.NewRows([]string{"extname", "nspname"})
	if src.found() {
		rows.AddRow(string(src.name), src.schema)
	}
	mock.ExpectQuery(preferredStatsProviderPattern).WillReturnRows(rows)
}

func expectViewColumns(mock sqlmock.Sqlmock, src queryStatsSource, view map[string]bool) {
	rows := sqlmock.NewRows([]string{"column_name"})
	for name := range view {
		rows.AddRow(name)
	}
	mock.ExpectQuery(`information_schema`).WithArgs(src.schema, string(src.name)).WillReturnRows(rows)
}

func TestFuncTopQueries_Handle(t *testing.T) {
	r, mock := newMockRouter(t)
	cols, err := availableTopQueriesColumns(pgssSource, pgssColumns111)
	require.NoError(t, err)

	names := make([]string, len(cols))
	row := func(dbid, userid int, query string) []driver.Value {
		values := make([]driver.Value, len(cols))
		for i, col := range cols {
			names[i] = col.Name
			switch col.Name {
			case "rowId":
				values[i] = fmt.Sprintf("[%d, %d, 42, true]", dbid, userid)
			case "query":
				values[i] = query
			case "database", "user", "queryid", "toplevel":
				values[i] = fmt.Sprintf("%s-%d", col.Name, dbid)
			default:
				if col.Type == funcapi.FieldTypeInteger {
					values[i] = int64(dbid)
				} else {
					values[i] = float64(userid)
				}
			}
		}
		return values
	}
	first, second := row(1, 10, "SELECT 1"), row(2, 10, "SELECT 1")

	// A cold read discovers the columns. Both reads work as standalone queries.
	for i, sort := range []string{"totalTime", "calls"} {
		if i == 0 {
			expectStatsSource(mock, pgssSource)
			expectViewColumns(mock, pgssSource, pgssColumns111)
		}
		mock.ExpectQuery(`GROUP BY s\.dbid, s\.userid, s\.queryid, s\.toplevel\s.*ORDER BY q\."` + sort + `" DESC`).
			WillReturnRows(sqlmock.NewRows(names).AddRow(first...).AddRow(second...))
	}

	for _, sort := range []string{"", "calls"} {
		params := funcapi.ResolveParams(Methods()[0].RequiredParams, map[string][]string{paramSort: {sort}})
		resp := r.Handle(context.Background(), topQueriesMethodID, params)
		require.Equal(t, 200, resp.Status, resp.Message)
		assert.Equal(t, "totalTime", resp.DefaultSortColumn)

		rowID := resp.Columns["rowId"].(map[string]any)
		assert.Equal(t, true, rowID["unique_key"])
		assert.Equal(t, false, rowID["visible"])
		assert.Equal(t, 0, rowID["index"])
		assert.Equal(t, false, resp.Columns["queryid"].(map[string]any)["unique_key"])
		assert.Contains(t, resp.Columns, "toplevel")

		data := resp.Data.([][]any)
		require.Len(t, data, 2)
		assert.Equal(t, "[1, 10, 42, true]", data[0][0])
		assert.Equal(t, "[2, 10, 42, true]", data[1][0])
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestFuncTopQueries_DetectsAgain(t *testing.T) {
	cols, err := availableTopQueriesColumns(pgssSource, pgssColumns111)
	require.NoError(t, err)
	names := make([]string, len(cols))
	for i, col := range cols {
		names[i] = col.Name
	}
	updated := func(mock sqlmock.Sqlmock) {
		expectViewColumns(mock, pgssSource, pgssColumns111)
		mock.ExpectQuery(`GROUP BY`).WillReturnRows(sqlmock.NewRows(names))
	}

	tests := map[string]struct {
		first       func(mock sqlmock.Sqlmock)
		second      func(mock sqlmock.Sqlmock)
		wantInFirst string
	}{
		"extension updated, a cached column was renamed": {
			first: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgssSource)
				expectViewColumns(mock, pgssSource, pgssColumns18)
				mock.ExpectQuery(`GROUP BY`).WillReturnError(&pgconn.PgError{Code: "42703", Message: `column s.blk_read_time does not exist`})
			},
			second: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgssSource)
				updated(mock)
			},
			wantInFirst: "blk_read_time",
		},
		"extension dropped and the other one installed": {
			first: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgsmSource)
				expectViewColumns(mock, pgsmSource, pgsmColumns24)
				mock.ExpectQuery(`GROUP BY`).WillReturnError(&pgconn.PgError{Code: "42P01", Message: `relation "public.pg_stat_monitor" does not exist`})
			},
			second: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgssSource)
				updated(mock)
			},
			wantInFirst: "does not exist",
		},
		"view columns not visible at first": {
			first: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgssSource)
				expectViewColumns(mock, pgssSource, nil)
			},
			second: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgssSource)
				updated(mock)
			},
			wantInFirst: "cannot read",
		},
		"only identity columns readable, then SELECT granted on the view": {
			first: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgssSource)
				expectViewColumns(mock, pgssSource, viewColumns("dbid userid queryid query toplevel"))
			},
			second: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgssSource)
				updated(mock)
			},
			wantInFirst: "cannot read",
		},
		"view not visible, then the extension dropped and the other one installed": {
			first: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgsmSource)
				expectViewColumns(mock, pgsmSource, nil)
			},
			second: func(mock sqlmock.Sqlmock) {
				expectStatsSource(mock, pgssSource)
				updated(mock)
			},
			wantInFirst: "cannot read",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r, mock := newMockRouter(t)
			tc.first(mock)
			tc.second(mock)

			resp := r.Handle(context.Background(), topQueriesMethodID, funcapi.ResolvedParams{})
			assert.Equal(t, 500, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.wantInFirst)

			resp = r.Handle(context.Background(), topQueriesMethodID, funcapi.ResolvedParams{})
			assert.Equal(t, 200, resp.Status, resp.Message)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
