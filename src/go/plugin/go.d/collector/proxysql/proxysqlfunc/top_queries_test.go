// SPDX-License-Identifier: GPL-3.0-or-later

package proxysqlfunc

import (
	"database/sql"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

func TestProxySQLMethods(t *testing.T) {
	methods := Methods()

	require.Len(t, methods, 1)
	assert.Equal(t, "top-queries", methods[0].ID)
	assert.Equal(t, "Top Queries", methods[0].Name)
	assert.NotEmpty(t, methods[0].RequiredParams)

	var sortParam *funcapi.ParamConfig
	for i := range methods[0].RequiredParams {
		if methods[0].RequiredParams[i].ID == "__sort" {
			sortParam = &methods[0].RequiredParams[i]
			break
		}
	}
	require.NotNil(t, sortParam, "expected __sort required param")
	assert.NotEmpty(t, sortParam.Options)
}

func TestProxySQLAllColumns_HasRequiredColumns(t *testing.T) {
	required := []string{"digest", "query", "calls", "totalTime"}

	cs := proxysqlColumnSet(proxysqlAllColumns)

	for _, id := range required {
		assert.True(t, cs.ContainsColumn(id), "column %s should be defined", id)
	}
}

func TestMapAndValidateProxySQLSortColumn(t *testing.T) {
	tests := map[string]struct {
		columns  []proxysqlColumn
		input    string
		expected string
	}{
		"valid totalTime": {
			columns:  []proxysqlColumn{{ColumnMeta: funcapi.ColumnMeta{Name: "totalTime"}}, {ColumnMeta: funcapi.ColumnMeta{Name: "calls"}}},
			input:    "totalTime",
			expected: "totalTime",
		},
		"invalid falls back to totalTime": {
			columns:  []proxysqlColumn{{ColumnMeta: funcapi.ColumnMeta{Name: "totalTime"}}, {ColumnMeta: funcapi.ColumnMeta{Name: "calls"}}},
			input:    "bad",
			expected: "totalTime",
		},
		"fallback to calls": {
			columns:  []proxysqlColumn{{ColumnMeta: funcapi.ColumnMeta{Name: "calls"}}},
			input:    "bad",
			expected: "calls",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cs := proxysqlColumnSet(tc.columns)
			assert.Equal(t, tc.expected, mapAndValidateProxySQLSortColumn(tc.input, cs))
		})
	}
}

func TestBuildProxySQLDynamicSQL(t *testing.T) {
	cols := []proxysqlColumn{
		{ColumnMeta: funcapi.ColumnMeta{Name: "digest", Type: funcapi.FieldTypeString}, DBColumn: "digest"},
		{ColumnMeta: funcapi.ColumnMeta{Name: "query", Type: funcapi.FieldTypeString}, DBColumn: "digest_text"},
		{ColumnMeta: funcapi.ColumnMeta{Name: "calls", Type: funcapi.FieldTypeInteger}, DBColumn: "count_star"},
		{ColumnMeta: funcapi.ColumnMeta{Name: "totalTime", Type: funcapi.FieldTypeDuration}, DBColumn: "sum_time", IsMicroseconds: true},
	}

	sql := buildProxySQLDynamicSQL(cols, "totalTime", 500)

	assert.Contains(t, sql, "stats_mysql_query_digest")
	assert.Contains(t, sql, "ORDER BY `totalTime` DESC")
	assert.Contains(t, sql, "LIMIT 500")
	assert.Contains(t, sql, "sum_time/1000 AS `totalTime`")
}

type testDeps struct{ db *sql.DB }

func (d testDeps) DB() (*sql.DB, error) { return d.db, nil }

func TestTopQueries(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectQuery("SELECT * FROM stats_mysql_query_digest WHERE 1=0").
		WillReturnRows(sqlmock.NewRows([]string{"digest_text", "count_star", "sum_time"})).RowsWillBeClosed()
	h := New(testDeps{db}, Config{Timeout: time.Second, Limit: 7})
	params, err := h.MethodParams(t.Context(), "top-queries")
	require.NoError(t, err)
	require.NotEmpty(t, params)
	// The handler must reuse discovery, select supported columns and honor the requested sort and configured limit.
	mock.ExpectQuery("SELECT digest_text AS `query`, count_star AS `calls`, sum_time/1000 AS `totalTime` FROM stats_mysql_query_digest ORDER BY `calls` DESC LIMIT 7").
		WillReturnRows(sqlmock.NewRows([]string{"query", "calls", "totalTime"}).AddRow("SELECT ?", 24, 7.5)).RowsWillBeClosed()
	resp := h.Handle(t.Context(), "top-queries", funcapi.ResolvedParams{
		"__sort": {Options: []funcapi.ParamOption{{ID: "calls"}}},
	})
	require.Equal(t, 200, resp.Status, resp.Message)
	assert.Equal(t, [][]any{{"SELECT ?", int64(24), 7.5}}, resp.Data)
	assert.Equal(t, params, resp.RequiredParams)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestTopQueriesDisabled(t *testing.T) {
	h := New(nil, Config{Disabled: true})
	_, err := h.MethodParams(t.Context(), "top-queries")
	require.ErrorContains(t, err, "disabled")
	assert.Equal(t, 503, h.Handle(t.Context(), "top-queries", nil).Status)
}
