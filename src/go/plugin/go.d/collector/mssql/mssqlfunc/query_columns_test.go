// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A server that lacks a column of SQL Server must not get a query for it.
func TestQueryColumns_FollowTheServer(t *testing.T) {
	ids := func(cols []queryColumn) []string {
		ids := make([]string, len(cols))
		for i, col := range cols {
			ids[i] = col.id
		}
		return ids
	}

	t.Run("Query Store without waits", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()
		expectQueryHistoryDatabases(mock, "it's ]")
		mock.ExpectQuery("query_store_wait_stats").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		mock.ExpectQuery(`SELECT TOP 0 \* FROM \[it's \]\]\]\.sys\.query_store_runtime_stats`).
			WillReturnRows(sqlmock.NewRows([]string{"Count_Executions", "avg_duration", "stdev_duration", "avg_dop"}))

		_, cols, err := openQueryHistory(t.Context(), newTestRouter(db).queryStore, topQueriesName, queryColumns)

		require.NoError(t, err)
		assert.Equal(t, []string{
			"queryHash", "query", "totalTime", "calls", "database", "avgTime", "stdevTime", "avgDop",
		}, ids(cols))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("Azure SQL Database", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()
		mock.ExpectQuery("sys.database_query_store_options").
			WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("shop"))
		mock.ExpectQuery("query_store_wait_stats").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		mock.ExpectQuery(`SELECT TOP 0 \* FROM sys\.query_store_runtime_stats`).
			WillReturnRows(sqlmock.NewRows([]string{"count_executions"}))
		router := newTestRouter(db)
		router.deps.(*testDeps).info = ServerInfo{
			MajorVersion:     12,
			AzureSQLDatabase: true,
		}

		_, cols, err := openQueryHistory(t.Context(), router.queryStore, topQueriesName, queryColumns)

		require.NoError(t, err)
		assert.Equal(t, []string{"queryHash", "query", "totalLockWait", "calls", "database"}, ids(cols))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("plan cache", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()
		mock.ExpectQuery("dm_exec_query_stats").WillReturnRows(sqlmock.NewRows([]string{
			"query_hash", "execution_count", "total_worker_time", "min_worker_time", "total_rows", "avg_duration",
		}))

		cols, err := newPlanCache(&testDeps{
			db: db,
		}).columns(t.Context(), queryColumns)

		require.NoError(t, err)
		assert.Equal(t, []string{
			"queryHash", "query", "totalCpu", "calls", "database", "avgCpu", "minCpu", "avgRows",
		}, ids(cols))
	})
}

func TestScanQueryColumns(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	cols := []queryColumn{
		queryColumns[queryColumnIndex(queryColumns, "query")],
		queryColumns[queryColumnIndex(queryColumns, "totalTime")],
		queryColumns[queryColumnIndex(queryColumns, "calls")],
	}
	mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{"query", "totalTime", "calls", "lastPlan"}).
		AddRow(strings.Repeat("q", maxQueryTextLength+1), 12.5, 7, 3).
		AddRow("(@a int"+strings.Repeat(",@b decimal(18,2)", 500)+")SELECT 1", 2.5, 1, 4).
		AddRow(nil, nil, nil, nil))
	rows, err := db.Query("SELECT")
	require.NoError(t, err)
	defer rows.Close()

	data, err := scanQueryColumns(rows, cols, 1)

	require.NoError(t, err)
	assert.Equal(t, [][]any{
		{strings.Repeat("q", maxQueryTextLength-3) + "...", 12.5, int64(7), int64(3)},
		{"SELECT 1", 2.5, int64(1), int64(4)},
		{nil, nil, nil, int64(0)},
	}, data)
}
