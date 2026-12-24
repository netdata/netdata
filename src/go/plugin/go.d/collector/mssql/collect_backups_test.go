// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The server is two hours ahead of UTC.
var (
	backupNowUTC   = time.Date(2026, 3, 10, 10, 0, 0, 0, time.UTC)
	backupNowLocal = backupNowUTC.Add(2 * time.Hour)
)

type testBackup struct {
	databaseID int64
	kind       string
	age        time.Duration
}

// expectBackups adds a read of the history after an ID. Without a backup, the row has only the ID.
func expectBackups(m sqlmock.Sqlmock, after, lastID int64, backups ...testBackup) {
	rows := backupRows()
	if len(backups) == 0 {
		rows.AddRow(lastID, nil, nil, nil, nil)
	}
	for _, b := range backups {
		rows.AddRow(lastID, b.databaseID, b.kind, backupNowLocal.Add(-b.age), backupNowUTC.Add(-b.age))
	}
	m.ExpectQuery(queryBackups).WithArgs(sql.Named("after", after)).WillReturnRows(rows)
}

// timesWithoutBackup collects once and returns the values by database and type.
func timesWithoutBackup(t *testing.T, c *Collector) map[string]time.Duration {
	t.Helper()
	require.NoError(t, runCycle(t, c, t.Context(), func(ctx context.Context) error {
		c.collectBackups(ctx)
		return nil
	}))

	got := make(map[string]time.Duration)
	c.MetricStore().Read().ForEachSeries(func(metric string, labels metrix.LabelView, value float64) {
		database, _ := labels.Get("database")
		kind := strings.TrimPrefix(metric, "database_time_without_backup_")
		got[database+" "+kind] = time.Duration(value) * time.Second
	})
	return got
}

func TestCollector_TimeWithoutBackup(t *testing.T) {
	const day = 24 * time.Hour
	// app exists for ten days.
	databases := func(hasLogBackups bool) *sqlmock.Rows {
		return backupDatabaseRows().
			AddRow(5, "app", backupNowLocal.Add(-10*day), hasLogBackups, backupNowLocal, backupNowUTC)
	}

	tests := map[string]struct {
		backups   []testBackup
		databases *sqlmock.Rows
		want      map[string]time.Duration
	}{
		"never backed up": {
			databases: databases(true),
			want: map[string]time.Duration{
				"app full": 10 * day,
				"app log":  10 * day,
			},
		},
		"all types": {
			backups: []testBackup{
				{5, "D", 3 * day},
				{5, "I", 7 * time.Hour},
				{5, "L", 15 * time.Minute},
			},
			databases: databases(true),
			want: map[string]time.Duration{
				"app full":         3 * day,
				"app differential": 7 * time.Hour,
				"app log":          15 * time.Minute,
			},
		},
		"no log backups in the simple recovery model": {
			backups: []testBackup{
				{5, "D", 3 * day},
				{5, "L", 5 * day},
			},
			databases: databases(false),
			want: map[string]time.Duration{
				"app full": 3 * day,
			},
		},
		"backups of an earlier database": {
			backups: []testBackup{
				{5, "D", 11 * day},
				{5, "I", 11 * day},
				{5, "L", 11 * day},
			},
			databases: databases(true),
			want: map[string]time.Duration{
				"app full": 10 * day,
				"app log":  10 * day,
			},
		},
		"backup in the second in which the database was created": {
			backups: []testBackup{
				{5, "D", 60 * time.Second},
			},
			databases: backupDatabaseRows().AddRow(
				5, "app", backupNowLocal.Add(-60*time.Second+300*time.Millisecond), false, backupNowLocal, backupNowUTC),
			want: map[string]time.Duration{
				"app full": 60 * time.Second,
			},
		},
		"internal database": {
			databases: backupDatabaseRows().
				AddRow(6, "model_msdb", backupNowLocal.Add(-day), true, backupNowLocal, backupNowUTC),
			want: map[string]time.Duration{},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			expectBackups(m, 0, 900, test.backups...)
			m.ExpectQuery(queryBackupDatabases).WillReturnRows(test.databases)

			assert.Equal(t, test.want, timesWithoutBackup(t, c))
		})
	}
}

// The offset of the server from UTC can change between a backup and now.
func TestCollector_TimeWithoutBackupAcrossClockChange(t *testing.T) {
	c, m := mockCollector(t)
	m.ExpectQuery(queryBackups).WillReturnRows(backupRows().
		AddRow(900, 5, "D", backupNowLocal.Add(-7*time.Hour), backupNowUTC.Add(-6*time.Hour)))
	m.ExpectQuery(queryBackupDatabases).WillReturnRows(backupDatabaseRows().
		AddRow(5, "app", backupNowLocal.Add(-24*time.Hour), false, backupNowLocal, backupNowUTC))

	assert.Equal(t, map[string]time.Duration{
		"app full": 6 * time.Hour,
	}, timesWithoutBackup(t, c))
}

func TestCollector_BackupHistoryIsReadInParts(t *testing.T) {
	c, m := mockCollector(t)
	// full collects once and returns the time without a full backup.
	full := func() time.Duration {
		t.Helper()
		m.ExpectQuery(queryBackupDatabases).WillReturnRows(backupDatabaseRows().
			AddRow(5, "app", backupNowLocal.Add(-240*time.Hour), false, backupNowLocal, backupNowUTC))
		return timesWithoutBackup(t, c)["app full"]
	}

	expectBackups(m, 0, 900, testBackup{5, "D", 30 * time.Hour})
	assert.Equal(t, 30*time.Hour, full(), "whole history")

	expectBackups(m, 800, 900)
	assert.Equal(t, 30*time.Hour, full(), "nothing new")

	expectBackups(m, 800, 902, testBackup{5, "D", time.Hour})
	assert.Equal(t, time.Hour, full(), "new backup")

	expectBackups(m, 802, 902, testBackup{5, "D", 2 * time.Hour})
	assert.Equal(t, time.Hour, full(), "a row that is read again does not replace a later backup")

	expectBackups(m, 802, 40)
	expectBackups(m, 0, 40, testBackup{5, "D", 50 * time.Hour})
	assert.Equal(t, time.Hour, full(), "deleted history")

	// The next answer comes from another server, or from this one after a restart.
	c.forgetOtherServer(serverStart.Add(time.Hour))
	expectBackups(m, 0, 5000, testBackup{5, "D", 70 * time.Hour})
	assert.Equal(t, 70*time.Hour, full(), "another server")
}

// A history that cannot be read within the timeout would otherwise keep the server busy.
func TestCollector_BackupHistoryTooLarge(t *testing.T) {
	c, m := mockCollector(t)
	m.ExpectQuery(queryBackups).WillReturnError(context.DeadlineExceeded)
	assert.Empty(t, timesWithoutBackup(t, c))

	assert.Empty(t, timesWithoutBackup(t, c), "no further query") // the mock fails on an unexpected one
	assert.NoError(t, m.ExpectationsWereMet())

	c.forgetOtherServer(serverStart)
	expectBackups(m, 0, 900)
	m.ExpectQuery(queryBackupDatabases).WillReturnRows(backupDatabaseRows())
	timesWithoutBackup(t, c)
	assert.NoError(t, m.ExpectationsWereMet(), "another server is asked at once")
}

// The time since the creation of a database would be wrong when its backups are unknown.
func TestCollector_BackupHistoryFailureLeavesGap(t *testing.T) {
	c, m := mockCollector(t)
	m.ExpectQuery(queryBackups).WillReturnError(errors.New("permission denied"))

	assert.Empty(t, timesWithoutBackup(t, c))
}
