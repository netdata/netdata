// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunningQueriesColumns_HasRequiredColumns(t *testing.T) {
	requiredNames := []string{
		"durationMs", "query", "datname", "usename",
		"applicationName", "clientAddr", "waitEvent", "pid",
		"state", "queryStart",
	}

	colNames := make(map[string]bool)
	for _, col := range runningQueriesColumns {
		colNames[col.Name] = true
	}

	for _, name := range requiredNames {
		assert.True(t, colNames[name], "column %s should be defined in runningQueriesColumns", name)
	}
}

func TestRunningQueriesColumns_HasValidMetadata(t *testing.T) {
	for _, col := range runningQueriesColumns {
		assert.NotEmpty(t, col.Name, "column must have Name")
		assert.NotEmpty(t, col.Tooltip, "column %s must have Tooltip", col.Name)
		assert.NotEqual(t, funcapi.FieldTypeNone, col.Type, "column %s must have Type", col.Name)
		assert.NotEmpty(t, col.sqlExpr, "column %s must have sqlExpr", col.Name)

		if col.Type == funcapi.FieldTypeDuration {
			assert.NotEmpty(t, col.Units, "duration column %s must have Units", col.Name)
		}

		if col.sortOpt {
			assert.NotEmpty(t, col.sortLbl, "sort option column %s must have sortLbl", col.Name)
		}
	}
}

func TestRunningQueriesColumns_HasDefaultSort(t *testing.T) {
	var defaultSortCol string
	for _, col := range runningQueriesColumns {
		if col.defaultSort {
			defaultSortCol = col.Name
			assert.Zero(t, col.minVersion, "the default sort column exists on every server version")
			assert.True(t, col.sortOpt, "the default sort column is a sort option")
			break
		}
	}
	assert.Equal(t, "durationMs", defaultSortCol, "durationMs should be the default sort column")
}

func TestRunningQueriesColumnsForVersion(t *testing.T) {
	tests := map[string]struct {
		pgVersion     int
		expectCols    []string
		notExpectCols []string
	}{
		"PG9 excludes version-gated columns": {
			pgVersion:     9_06_00,
			expectCols:    []string{"durationMs", "query", "pid", "state"},
			notExpectCols: []string{"backendType", "leaderPid", "queryId"},
		},
		"PG10 includes backendType": {
			pgVersion:     pgVersion10,
			expectCols:    []string{"durationMs", "query", "backendType"},
			notExpectCols: []string{"leaderPid", "queryId"},
		},
		"PG13 includes leaderPid": {
			pgVersion:     pgVersion13,
			expectCols:    []string{"durationMs", "backendType", "leaderPid"},
			notExpectCols: []string{"queryId"},
		},
		"PG14 includes queryId": {
			pgVersion:  pgVersion14,
			expectCols: []string{"durationMs", "backendType", "leaderPid", "queryId"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cols := runningQueriesColumnsForVersion(tc.pgVersion)
			colNames := make(map[string]bool)
			for _, col := range cols {
				colNames[col.Name] = true
			}

			for _, expected := range tc.expectCols {
				assert.True(t, colNames[expected], "expected column %s for PG version %d", expected, tc.pgVersion)
			}
			for _, notExpected := range tc.notExpectCols {
				assert.False(t, colNames[notExpected], "did not expect column %s for PG version %d", notExpected, tc.pgVersion)
			}
		})
	}
}

func TestResolveSortColumn_RunningQueries(t *testing.T) {
	cols := runningQueriesColumnsForVersion(pgVersion14)

	tests := map[string]struct {
		input    string
		expected string
	}{
		"valid sort option durationMs": {
			input:    "durationMs",
			expected: "durationMs",
		},
		"valid sort option queryStart": {
			input:    "queryStart",
			expected: "queryStart",
		},
		"invalid column falls back to default": {
			input:    "invalid_column",
			expected: "durationMs",
		},
		"empty string falls back to default": {
			input:    "",
			expected: "durationMs",
		},
		"SQL injection attempt falls back to default": {
			input:    "'; DROP TABLE users;--",
			expected: "durationMs",
		},
		"non-sortable column falls back to default": {
			input:    "query", // query column has sortOpt: false
			expected: "durationMs",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			result := resolveSortColumn(tc.input, cols).Name
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestRunningQueriesSQL(t *testing.T) {
	cols := runningQueriesColumnsForVersion(pgVersion14)

	query := runningQueriesSQL(cols, resolveSortColumn("durationMs", cols))

	assert.Contains(t, query, "pg_stat_activity")
	assert.Contains(t, query, "WHERE state = 'active'")
	assert.Contains(t, query, "pid != pg_backend_pid()")
	assert.Contains(t, query, "LIMIT 500")
	assert.Contains(t, query, "ORDER BY")
	assert.Contains(t, query, "DESC NULLS LAST")
	// Check that durationMs expression is used for sorting
	assert.Contains(t, query, "EXTRACT(EPOCH FROM (pg_catalog.clock_timestamp() - query_start)) * 1000")
}

func TestRunningQueriesSQL_SortByQueryStart(t *testing.T) {
	cols := runningQueriesColumnsForVersion(pgVersion14)

	query := runningQueriesSQL(cols, resolveSortColumn("queryStart", cols))

	// Should use query_start for ORDER BY
	assert.True(t, strings.Contains(query, "ORDER BY query_start DESC"),
		"expected ORDER BY query_start DESC in query")
}

func TestRunningQueriesSelectClause(t *testing.T) {
	cols := runningQueriesColumnsForVersion(pgVersion14)

	selectClause := runningQueriesSelectClause(cols)

	// Should contain key DB columns
	assert.Contains(t, selectClause, "EXTRACT(EPOCH FROM (pg_catalog.clock_timestamp() - query_start)) * 1000")
	assert.Contains(t, selectClause, "query")
	assert.Contains(t, selectClause, "datname")
	assert.Contains(t, selectClause, "pid")
	assert.Contains(t, selectClause, "backend_type")   // PG10+
	assert.Contains(t, selectClause, "query_id::text") // PG14+
}

func TestFormatRunningQueriesValue(t *testing.T) {

	tests := map[string]struct {
		value    any
		col      runningQueriesColumn
		expected any
	}{
		"nil returns nil": {
			value:    nil,
			col:      runningQueriesColumn{ColumnMeta: funcapi.ColumnMeta{Type: funcapi.FieldTypeString}},
			expected: nil,
		},
		"string passthrough": {
			value:    "test_value",
			col:      runningQueriesColumn{ColumnMeta: funcapi.ColumnMeta{Type: funcapi.FieldTypeString}},
			expected: "test_value",
		},
		"int64 passthrough": {
			value:    int64(12345),
			col:      runningQueriesColumn{ColumnMeta: funcapi.ColumnMeta{Type: funcapi.FieldTypeInteger}},
			expected: int64(12345),
		},
		"int32 converts to int64": {
			value:    int32(123),
			col:      runningQueriesColumn{ColumnMeta: funcapi.ColumnMeta{Type: funcapi.FieldTypeInteger}},
			expected: int64(123),
		},
		"int converts to int64": {
			value:    int(456),
			col:      runningQueriesColumn{ColumnMeta: funcapi.ColumnMeta{Type: funcapi.FieldTypeInteger}},
			expected: int64(456),
		},
		"float64 duration passthrough": {
			value:    float64(123.456),
			col:      runningQueriesColumn{ColumnMeta: funcapi.ColumnMeta{Type: funcapi.FieldTypeDuration}},
			expected: float64(123.456),
		},
		"int64 duration converts to float64": {
			value:    int64(100),
			col:      runningQueriesColumn{ColumnMeta: funcapi.ColumnMeta{Type: funcapi.FieldTypeDuration}},
			expected: float64(100),
		},
		"timestamp converts to epoch milliseconds": {
			value:    time.Date(2026, 12, 6, 12, 17, 26, 597932000, time.FixedZone("", 2*60*60)),
			col:      runningQueriesColumn{ColumnMeta: funcapi.ColumnMeta{Type: funcapi.FieldTypeTimestamp}},
			expected: time.Date(2026, 12, 6, 10, 17, 26, 597000000, time.UTC).UnixMilli(),
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			result := formatRunningQueriesValue(tc.value, tc.col)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestFormatRunningQueriesValue_QueryTruncation(t *testing.T) {

	// Create a string longer than maxQueryTextLength (4096)
	longQuery := strings.Repeat("SELECT * FROM very_long_table_name WHERE id = 1; ", 200)
	assert.Greater(t, len(longQuery), maxQueryTextLength)

	col := runningQueriesColumn{
		ColumnMeta: funcapi.ColumnMeta{Name: "query", Type: funcapi.FieldTypeString},
	}

	result := formatRunningQueriesValue(longQuery, col)
	resultStr := result.(string)

	assert.LessOrEqual(t, len(resultStr), maxQueryTextLength+50, // Allow some buffer for truncation marker
		"query text should be truncated")
}

func TestFormatRunningQueriesValue_NonQueryStringNotTruncated(t *testing.T) {

	// Long string but NOT the query column
	longValue := strings.Repeat("a", 5000)

	col := runningQueriesColumn{
		ColumnMeta: funcapi.ColumnMeta{Name: "datname", Type: funcapi.FieldTypeString},
	}

	result := formatRunningQueriesValue(longValue, col)
	resultStr := result.(string)

	assert.Equal(t, len(longValue), len(resultStr), "non-query string columns should not be truncated")
}

func TestFuncRunningQueries_Handle(t *testing.T) {
	r, mock := newMockRouter(t)
	cols := runningQueriesColumnsForVersion(pgVersion14)
	names := make([]string, len(cols))
	values := make([]driver.Value, len(cols))
	for i, col := range cols {
		names[i] = col.Name
		switch col.Name {
		case "durationMs":
			values[i] = 1.5
		case "pid":
			values[i] = int64(4242)
		case "query":
			values[i] = "SELECT 1"
		default:
			values[i] = nil
		}
	}

	// Each request reads the server version: an upgrade or a failover behind the address changes the columns. The
	// first request finds PostgreSQL 13, which has no query_id; the second finds PostgreSQL 14.
	cols13 := runningQueriesColumnsForVersion(pgVersion13)
	require.Less(t, len(cols13), len(cols))
	names13 := make([]string, len(cols13))
	for i, col := range cols13 {
		names13[i] = col.Name
	}
	mock.ExpectQuery(`SHOW server_version_num`).WillReturnRows(sqlmock.NewRows([]string{"server_version_num"}).AddRow(pgVersion13))
	mock.ExpectQuery(`FROM pg_stat_activity`).WillReturnRows(sqlmock.NewRows(names13))
	mock.ExpectQuery(`SHOW server_version_num`).WillReturnRows(sqlmock.NewRows([]string{"server_version_num"}).AddRow(pgVersion14))
	mock.ExpectQuery(`FROM pg_stat_activity`).WillReturnRows(sqlmock.NewRows(names).AddRow(values...))

	params := funcapi.ResolveParams(Methods()[1].RequiredParams, nil)
	empty := r.Handle(context.Background(), runningQueriesMethodID, params)
	require.Equal(t, 200, empty.Status, empty.Message)
	assert.Equal(t, "No active queries found.", empty.Message)
	assert.Equal(t, "Currently executing queries from pg_stat_activity", empty.Help)
	assert.Equal(t, [][]any{}, empty.Data)
	assert.Equal(t, "durationMs", empty.DefaultSortColumn)
	assert.Len(t, empty.Columns, len(cols13))

	resp := r.Handle(context.Background(), runningQueriesMethodID, params)
	require.Equal(t, 200, resp.Status, resp.Message)
	assert.Empty(t, resp.Message)
	assert.Equal(t, runningQueriesFunctionConfig().Help, resp.Help)
	assert.Equal(t, "durationMs", resp.DefaultSortColumn)
	assert.Len(t, resp.Columns, len(cols))
	data := resp.Data.([][]any)
	require.Len(t, data, 1)
	assert.Equal(t, 1.5, data[0][0])
	assert.Equal(t, "SELECT 1", data[0][1])

	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRunningQueriesFunctionConfig(t *testing.T) {
	config := runningQueriesFunctionConfig()

	assert.Equal(t, "running-queries", config.ID)
	assert.Equal(t, "Running Queries", config.Name)
	assert.Equal(t, 10, config.UpdateEvery)
	assert.True(t, config.RequireCloud)
	assert.NotEmpty(t, config.Help)
	assert.NotEmpty(t, config.RequiredParams)
}
