// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryColumns_HasRequiredColumns(t *testing.T) {
	required := []string{"query", "totalTime", "calls"}

	cs := queryColumnSet(queryColumns)
	for _, id := range required {
		assert.True(t, cs.ContainsColumn(id), "column %s should be defined", id)
	}
}

func TestAvailableQueryColumns_PerSource(t *testing.T) {
	// A SQL Server 2014 plan cache: no DOP and no memory grant columns.
	planCache2014 := map[string]bool{
		"query_hash": true, "execution_count": true,
		"total_elapsed_time": true, "min_elapsed_time": true,
		"total_worker_time": true, "total_rows": true,
	}
	queryStore := map[string]bool{
		"count_executions": true, "avg_duration": true, "min_duration": true,
		"stdev_duration": true, "avg_cpu_time": true, "avg_query_max_used_memory": true,
	}

	tests := map[string]struct {
		source     statsSource
		available  map[string]bool
		want       []string
		wantAbsent []string
	}{
		"query store keeps its stdev and memory columns": {
			source:     statsSourceQueryStore,
			available:  queryStore,
			want:       []string{"calls", "totalTime", "avgTime", "minTime", "stdevTime", "avgCpu", "avgMemory"},
			wantAbsent: []string{"lastTime", "avgReads", "avgDop"},
		},
		"plan cache offers only what the DMV exposes": {
			source:     statsSourcePlanCache,
			available:  planCache2014,
			want:       []string{"calls", "totalTime", "avgTime", "minTime", "avgCpu", "avgRows"},
			wantAbsent: []string{"stdevTime", "avgMemory", "avgDop", "avgLogBytes", "avgTempdb"},
		},
		"a source column set never leaks across sources": {
			source:     statsSourcePlanCache,
			available:  queryStore,
			want:       []string{"queryHash", "query", "database"},
			wantAbsent: []string{"calls", "totalTime", "avgCpu"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			cols := availableQueryColumns(queryColumns, test.source, test.available)
			got := make(map[string]bool, len(cols))
			for _, col := range cols {
				got[col.Name] = true
			}
			// Identity columns are computed, never probed, so they are always offered.
			for _, id := range []string{"queryHash", "query", "database"} {
				assert.True(t, got[id], "identity column %s must always be present", id)
			}
			for _, id := range test.want {
				assert.True(t, got[id], "expected column %s", id)
			}
			for _, id := range test.wantAbsent {
				assert.False(t, got[id], "unexpected column %s", id)
			}
		})
	}
}

func TestScanQueryRows(t *testing.T) {
	makeCols := func() []queryColumn {
		return []queryColumn{
			{ColumnMeta: funcapi.ColumnMeta{
				Name: "query",
				Type: funcapi.FieldTypeString,
			}},
			{ColumnMeta: funcapi.ColumnMeta{
				Name: "calls",
				Type: funcapi.FieldTypeInteger,
			}},
			{ColumnMeta: funcapi.ColumnMeta{
				Name: "totalTime",
				Type: funcapi.FieldTypeDuration,
			}},
			{ColumnMeta: funcapi.ColumnMeta{
				Name: "ignored",
				Type: funcapi.FieldTypeBoolean,
			}},
		}
	}

	t.Run("scans values and truncates query text", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		defer func() { _ = db.Close() }()

		query := "SELECT scan"
		longQuery := strings.Repeat("q", maxQueryTextLength+256)
		mock.ExpectQuery(query).
			WillReturnRows(sqlmock.NewRows([]string{"query", "calls", "totalTime", "ignored"}).
				AddRow(longQuery, int64(7), float64(12.5), "x"))

		rows, err := db.QueryContext(context.Background(), query)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()

		data, err := scanQueryRows(rows, makeCols())
		require.NoError(t, err)
		require.Len(t, data, 1)
		require.Len(t, data[0], 4)

		s, ok := data[0][0].(string)
		require.True(t, ok)
		assert.Len(t, s, maxQueryTextLength)
		assert.EqualValues(t, 7, data[0][1])
		assert.EqualValues(t, 12.5, data[0][2])
		assert.Nil(t, data[0][3])
		assert.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("null values use typed defaults", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		defer func() { _ = db.Close() }()

		query := "SELECT nulls"
		mock.ExpectQuery(query).
			WillReturnRows(sqlmock.NewRows([]string{"query", "calls", "totalTime", "ignored"}).
				AddRow(nil, nil, nil, nil))

		rows, err := db.QueryContext(context.Background(), query)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()

		data, err := scanQueryRows(rows, makeCols())
		require.NoError(t, err)
		require.Len(t, data, 1)
		assert.Equal(t, "", data[0][0])
		assert.EqualValues(t, 0, data[0][1])
		assert.EqualValues(t, 0.0, data[0][2])
		assert.Nil(t, data[0][3])
		assert.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("scan error is returned", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		defer func() { _ = db.Close() }()

		query := "SELECT mismatch"
		mock.ExpectQuery(query).
			WillReturnRows(sqlmock.NewRows([]string{"query"}).AddRow("x"))

		rows, err := db.QueryContext(context.Background(), query)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()

		_, err = scanQueryRows(rows, makeCols())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "row scan failed")
		assert.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("rows iteration error is returned", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		defer func() { _ = db.Close() }()

		query := "SELECT rowerr"
		rerr := errors.New("row iteration failed")
		mock.ExpectQuery(query).
			WillReturnRows(sqlmock.NewRows([]string{"query", "calls", "totalTime", "ignored"}).
				AddRow("ok", int64(1), float64(1), nil).
				AddRow("bad", int64(2), float64(2), nil).
				RowError(1, rerr))

		rows, err := db.QueryContext(context.Background(), query)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()

		_, err = scanQueryRows(rows, makeCols())
		require.Error(t, err)
		assert.ErrorIs(t, err, rerr)
		assert.NoError(t, mock.ExpectationsWereMet())
	})
}
