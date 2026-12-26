// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	mssqldb "github.com/microsoft/go-mssqldb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// These tests create their own databases and drop them. Run them with MSSQL_DSN of a login that may create databases
// and go test -tags=integration -run 'TestIntegration_(CreateDatabase|RestoringDatabase)'.

func TestIntegration_CreateDatabase(t *testing.T) {
	db := openAdmin(t)
	existing := createTestDatabase(t, db, "existing")
	mustExec(t, db, "ALTER DATABASE "+existing+" SET QUERY_STORE = ON")
	mustExec(t, db, "BACKUP DATABASE "+existing+" TO DISK = 'NUL'")
	mustExec(t, db, "BACKUP DATABASE "+existing+" TO DISK = 'NUL' WITH DIFFERENTIAL")
	created, running := holdCreateDatabase(t, db)

	newCollector := func(t *testing.T) *Collector {
		c := New()
		c.DSN = getDSN(t)
		c.Timeout = confopt.Duration(2 * time.Second)
		c.Functions.TopQueries.Timeout = confopt.Duration(5 * time.Second)
		c.Functions.QueryHistory.Timeout = confopt.Duration(5 * time.Second)
		require.NoError(t, c.Init(t.Context()))
		t.Cleanup(func() { c.Cleanup(context.Background()) })
		return c
	}

	t.Run("metrics", func(t *testing.T) {
		c := newCollector(t)
		require.NoError(t, c.Check(t.Context()))
		require.NoError(t, collectCycle(t, c, t.Context()))

		assert.Equal(t, "online", activeDatabaseState(c, existing))
		assert.Empty(t, activeDatabaseState(c, created), "SQL Server does not show the state of the database yet")
		_, ok := c.MetricStore().Read().Value("database_log_percent_used", metrix.Labels{
			"database": existing,
		})
		assert.True(t, ok, "log size of the existing database")
		_, ok = c.MetricStore().Read().MeasureSet("database_time_without_backup", metrix.Labels{
			"database": existing,
		})
		assert.True(t, ok, "time without a backup of the existing database")
		// A full backup can fall back to creation age. Only matching msdb history
		// can produce the differential dimension.
		_, ok = c.MetricStore().Read().Value("database_time_without_backup_differential", metrix.Labels{
			"database": existing,
		})
		assert.True(t, ok, "the existing database's backup must remain visible during CREATE DATABASE")
	})
	t.Run("top-queries", func(t *testing.T) {
		response := callFunction(t.Context(), newCollector(t).funcRouter, "top-queries")
		assert.Equal(t, 200, response.Status, response.Message)
	})
	t.Run("query-history", func(t *testing.T) {
		router := newCollector(t).funcRouter.(funcapi.RawMethodHandler)
		response := router.HandleRaw(t.Context(), funcapi.RawMethodRequest{
			Method: "query-history",
		})
		assert.Equal(t, 200, response.Status, response.Message)
	})

	assert.True(t, running(), "CREATE DATABASE must still run, otherwise nothing above was tested")
}

func TestIntegration_BackupHistory(t *testing.T) {
	db := openAdmin(t)
	name := createTestDatabase(t, db, "history")
	mustExec(t, db, "BACKUP DATABASE "+name+" TO DISK = 'NUL'")
	mustExec(t, db, "BACKUP DATABASE "+name+" TO DISK = 'NUL' WITH DIFFERENTIAL")
	c := New()
	c.DSN = getDSN(t)
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(context.Background())
	require.NoError(t, c.ensureConnection(t.Context()))

	// Model cleanup holding a lock, without modifying any backup history.
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var lockedID int
	require.NoError(t, tx.QueryRowContext(t.Context(), `
SELECT backup_set_id FROM msdb.dbo.backupset WITH (XLOCK, ROWLOCK)
WHERE database_name = @p1 AND type = 'I'`, name).Scan(&lockedID))
	assert.Empty(t, timesWithoutBackup(t, c))
	require.NoError(t, tx.Rollback())
	require.Contains(t, timesWithoutBackup(t, c), name+" differential")

	// A rapid rename can leave both the GUID and the whole creation second unchanged.
	renamed := name + "_new"
	mustExec(t, db, "ALTER DATABASE "+name+" MODIFY NAME = "+renamed)
	defer mustExec(t, db, "ALTER DATABASE "+renamed+" MODIFY NAME = "+name)
	got := timesWithoutBackup(t, c)
	assert.Contains(t, got, renamed+" full")
	assert.NotContains(t, got, renamed+" differential")
}

func TestIntegration_ClosedDatabase(t *testing.T) {
	db := openAdmin(t)
	// With only closed user databases the backup query has no row to look up, and the test proves nothing.
	open := createTestDatabase(t, db, "open")
	name := createTestDatabase(t, db, "autoclose")
	mustExec(t, db, "BACKUP DATABASE "+name+" TO DISK = 'NUL'")
	mustExec(t, db, "BACKUP DATABASE "+name+" TO DISK = 'NUL' WITH DIFFERENTIAL")
	mustExec(t, db, "ALTER DATABASE "+name+" SET AUTO_CLOSE ON")
	mustExec(t, db, "USE "+name+"; SELECT DB_NAME()")
	closed := func() bool {
		var isClosed bool
		err := db.QueryRowContext(t.Context(),
			"SELECT CASE WHEN collation_name IS NULL THEN 1 ELSE 0 END FROM sys.databases WHERE name=@p1",
			name).Scan(&isClosed)
		return err == nil && isClosed
	}
	// A database that was opened closes again soon, so look for the start in the log of the server.
	starts := func() int {
		rows, err := db.QueryContext(t.Context(),
			"EXEC sys.sp_readerrorlog 0, 1, N'Starting up database', @p1", "'"+name+"'")
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		count := 0
		for rows.Next() {
			count++
		}
		require.NoError(t, rows.Err())
		return count
	}
	require.Eventually(t, closed, 15*time.Second, 100*time.Millisecond)
	c := New()
	c.DSN = getDSN(t)
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(context.Background())
	require.NoError(t, c.ensureConnection(t.Context()))
	before := starts()
	require.Positive(t, before)
	got := timesWithoutBackup(t, c)
	assert.Contains(t, got, open+" full")
	assert.NotContains(t, got, name+" full")
	require.NoError(t, collectCycle(t, c, t.Context()))
	assert.True(t, closed())
	assert.Equal(t, before, starts(), "a collection cycle must not open a closed database")
	mustExec(t, db, "ALTER DATABASE "+name+" SET AUTO_CLOSE OFF")
	assert.Contains(t, timesWithoutBackup(t, c), name+" differential")
}

func TestIntegration_RestoringDatabase(t *testing.T) {
	db := openAdmin(t)
	name := createTestDatabase(t, db, "restoring")
	// A log backup with NORECOVERY leaves the database as a restore does before its last step.
	mustExec(t, db, "ALTER DATABASE "+name+" SET RECOVERY FULL")
	mustExec(t, db, "BACKUP DATABASE "+name+" TO DISK = 'NUL'")
	mustExec(t, db, "BACKUP LOG "+name+" TO DISK = 'NUL' WITH NORECOVERY")

	c := New()
	c.DSN = getDSN(t)
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(context.Background())
	require.NoError(t, collectCycle(t, c, t.Context()))

	assert.Equal(t, "restoring", activeDatabaseState(c, name))
}

func openAdmin(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlserver", getDSN(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func mustExec(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), query)
	require.NoError(t, err, query)
}

func createTestDatabase(t *testing.T, db *sql.DB, prefix string) string {
	t.Helper()
	name := fmt.Sprintf("nd_%s_%d", prefix, time.Now().UnixNano())
	mustExec(t, db, "CREATE DATABASE "+name)
	t.Cleanup(func() {
		_, err := db.Exec("DROP DATABASE " + name)
		assert.NoError(t, err)
	})
	return name
}

// holdCreateDatabase starts a CREATE DATABASE that waits, for up to 20 seconds, until the session that uses the model
// database is gone. Meanwhile it holds the locks of a CREATE DATABASE that writes large files.
func holdCreateDatabase(t *testing.T, db *sql.DB) (name string, running func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	// The backup history knows the name from an earlier database.
	name = fmt.Sprintf("nd_created_%d", time.Now().UnixNano())
	mustExec(t, db, "CREATE DATABASE "+name)
	mustExec(t, db, "BACKUP DATABASE "+name+" TO DISK = 'NUL'")
	mustExec(t, db, "DROP DATABASE "+name)

	model, err := db.Conn(ctx)
	require.NoError(t, err)
	_, err = model.ExecContext(ctx, "USE model")
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		_, err := db.ExecContext(ctx, "CREATE DATABASE "+name)
		done <- err
	}()
	t.Cleanup(func() {
		defer cancel()
		_, err := model.ExecContext(ctx, "USE master")
		assert.NoError(t, err)
		assert.NoError(t, model.Close())
		assert.NoError(t, <-done)
		_, err = db.ExecContext(ctx, "DROP DATABASE IF EXISTS "+name)
		assert.NoError(t, err)
	})

	require.Eventually(t, func() bool {
		var count int
		err := db.QueryRowContext(ctx, "SET LOCK_TIMEOUT 0; SELECT COUNT(*) FROM sys.databases").Scan(&count)
		var sqlErr mssqldb.Error
		return errors.As(err, &sqlErr) && sqlErr.Number == 1222 // lock request time out period exceeded
	}, 10*time.Second, 50*time.Millisecond, "CREATE DATABASE must lock its row in sys.databases")
	return name, func() bool { return len(done) == 0 }
}

// activeDatabaseState returns an empty string when the database has no state.
func activeDatabaseState(c *Collector, database string) string {
	point, _ := c.MetricStore().Read().StateSet("database_state", metrix.Labels{
		"database": database,
	})
	for state, active := range point.States {
		if active {
			return state
		}
	}
	return ""
}
