// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTopQueriesColumns_HasRequiredColumns(t *testing.T) {
	// Verify all required base columns are defined
	requiredIDs := []string{
		"queryid", "query", "database", "user", "calls",
		"totalTime", "meanTime", "minTime", "maxTime",
		"rows", "sharedBlksHit", "sharedBlksRead", "tempBlksWritten",
	}

	cs := topQueriesColumnSet(topQueriesColumns)

	for _, id := range requiredIDs {
		assert.True(t, cs.ContainsColumn(id), "column %s should be defined in topQueriesColumns", id)
	}
}

func TestTopQueriesColumns_HasValidMetadata(t *testing.T) {
	for _, col := range topQueriesColumns {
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

func TestTopQueriesColumnSet_BuildColumns(t *testing.T) {
	cols := []statementColumn{
		{ColumnMeta: funcapi.ColumnMeta{Name: "queryid", Tooltip: "Query ID", Type: funcapi.FieldTypeString, Visible: false, UniqueKey: true, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect, Sortable: true}},
		{ColumnMeta: funcapi.ColumnMeta{Name: "query", Tooltip: "Query", Type: funcapi.FieldTypeString, Visible: true, Sticky: true, FullWidth: true, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect, Sortable: true}},
		{ColumnMeta: funcapi.ColumnMeta{Name: "totalTime", Tooltip: "Total Time", Type: funcapi.FieldTypeDuration, Units: "seconds", Visible: true, Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummarySum, Filter: funcapi.FieldFilterRange, Sortable: true}},
	}

	cs := topQueriesColumnSet(cols)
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

func TestTopQueriesColumns_Derivation(t *testing.T) {
	names := make(map[string]bool)
	var uniqueKeys []string
	for _, col := range topQueriesColumns {
		names[col.Name] = true
		if col.UniqueKey {
			uniqueKeys = append(uniqueKeys, col.Name)
		}
	}
	assert.Equal(t, []string{"rowId"}, uniqueKeys, "exactly one unique key column")
	assert.Len(t, names, len(topQueriesColumns), "column names are unique")

	for _, col := range topQueriesColumns {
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
		src       statsView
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
			cols, err := availableColumns(tc.src, tc.view)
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
