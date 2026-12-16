// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Azure SQL Database reports ProductVersion 12.x but does expose Query Store.
func TestQueryStoreSupported_AzureSQLDatabaseReportingVersion12(t *testing.T) {
	store := newQueryStore(&testDeps{
		info: ServerInfo{
			MajorVersion:     12,
			AzureSQLDatabase: true,
		},
	})

	supported, err := store.supported(context.Background())
	require.NoError(t, err)
	assert.True(t, supported)
}

func TestQueryStoreSupported_RespectsContextWhileAnotherProbeRuns(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	mock.MatchExpectationsInOrder(false)

	mock.ExpectQuery("SELECT TOP 1 name").
		WillDelayFor(300 * time.Millisecond).
		WillReturnError(sql.ErrNoRows)

	store := newQueryStore(&testDeps{
		db: db,
	})

	discoveryDone := make(chan error, 1)
	go func() {
		_, err := store.columns(context.Background())
		discoveryDone <- err
	}()

	// Wait until column discovery is inside the delayed database query.
	require.Eventually(t, func() bool { return db.Stats().InUse == 1 }, time.Second, time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	supported, err := store.supported(ctx)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, supported)
	assert.Less(t, time.Since(started), 250*time.Millisecond)
	assert.ErrorIs(t, <-discoveryDone, errQueryStoreNotEnabled)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQueryStoreColumns_RespectsContextWhileAnotherProbeRuns(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(2)
	mock.MatchExpectationsInOrder(false)

	mock.ExpectQuery("SELECT TOP 1 name").
		WillDelayFor(300 * time.Millisecond).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("SELECT TOP 1 name").
		WillDelayFor(300 * time.Millisecond).
		WillReturnError(sql.ErrNoRows)

	store := newQueryStore(&testDeps{
		db: db,
	})

	firstDone := make(chan error, 1)
	go func() {
		_, err := store.columns(context.Background())
		firstDone <- err
	}()

	require.Eventually(t, func() bool { return db.Stats().InUse == 1 }, time.Second, time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err = store.columns(ctx)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(started), 250*time.Millisecond)
	assert.ErrorIs(t, <-firstDone, errQueryStoreNotEnabled)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQueryStoreColumns_EscapesDatabaseIdentifier(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("SELECT TOP 1 name").
		WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("db]name"))
	mock.ExpectQuery(`SELECT TOP 0 \* FROM \[db\]\]name\]\.sys\.query_store_runtime_stats`).
		WillReturnRows(sqlmock.NewRows([]string{"count_executions", "avg_duration"}))

	store := newQueryStore(&testDeps{
		db: db,
	})

	cols, err := store.columns(context.Background())
	require.NoError(t, err)
	assert.True(t, cols["count_executions"])
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQueryStoreColumns_AzureSQLDatabaseUsesCurrentDatabase(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("sys.database_query_store_options").
		WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("azure-db"))
	mock.ExpectQuery(`SELECT TOP 0 \* FROM sys\.query_store_runtime_stats`).
		WillReturnRows(sqlmock.NewRows([]string{"count_executions", "avg_duration"}))

	store := newQueryStore(&testDeps{
		db: db,
		info: ServerInfo{
			MajorVersion:     12,
			AzureSQLDatabase: true,
		},
	})

	cols, err := store.columns(context.Background())
	require.NoError(t, err)
	assert.True(t, cols["count_executions"])
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQueryStoreSQL_QuotesDatabaseLabel(t *testing.T) {
	store := newQueryStore(&testDeps{})
	query := store.buildSQL([]queryColumn{queryColumns[2], queryColumns[3]}, "calls", queryStoreFilter{}, 10)

	assert.Contains(t, query, "N' + QUOTENAME(name, '''') + N'")
	assert.NotContains(t, query, "''' + name + N'''")
}

// One database that cannot be opened fails the whole statement, so the probe and the statement must leave out the same.
func TestQueryStore_LeavesOutDatabasesThatCannotBeOpened(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT TOP 1 name" + queryStoreDatabases)).WillReturnError(sql.ErrNoRows)

	store := newQueryStore(&testDeps{
		db: db,
	})

	_, err = store.columns(context.Background())
	assert.ErrorIs(t, err, errQueryStoreNotEnabled)
	assert.Contains(t, store.buildSQL(queryColumns[:4], "calls", queryStoreFilter{}, 10), queryStoreDatabases)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQueryStoreSQL_AzureSQLDatabaseUsesCurrentDatabase(t *testing.T) {
	store := newQueryStore(&testDeps{
		info: ServerInfo{
			MajorVersion:     12,
			AzureSQLDatabase: true,
		},
	})

	query := store.buildSQL([]queryColumn{queryColumns[2], queryColumns[3]}, "calls", queryStoreFilter{}, 10)

	assert.Contains(t, query, "DB_NAME() AS [database]")
	assert.Contains(t, query, "FROM sys.query_store_query q")
	assert.NotContains(t, query, "FROM sys.databases")
	assert.NotContains(t, query, "QUOTENAME(name)")
}
