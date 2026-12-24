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

var appCreated = backupNowLocal.Add(-240 * time.Hour)

type testBackup struct {
	guid string
	kind string
	age  time.Duration
}

func appDatabases() *sqlmock.Rows {
	return backupDatabaseRows().AddRow(5, "app", "A", appCreated, true, backupNowLocal, backupNowUTC)
}

func expectBackups(m sqlmock.Sqlmock, after, lastID int64, backups ...testBackup) {
	rows := backupRows()
	if len(backups) == 0 {
		rows.AddRow(lastID, nil, nil, nil, nil)
	}
	for _, b := range backups {
		rows.AddRow(lastID, b.guid, appCreated, b.kind, backupNowUTC.Add(-b.age))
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
			AddRow(5, "app", "A", backupNowLocal.Add(-10*day), hasLogBackups, backupNowLocal, backupNowUTC)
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
				{"A", "D", 3 * day},
				{"A", "I", 7 * time.Hour},
				{"A", "L", 15 * time.Minute},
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
				{"A", "D", 3 * day},
				{"A", "L", 5 * day},
			},
			databases: databases(false),
			want: map[string]time.Duration{
				"app full": 3 * day,
			},
		},
		"backups of an earlier database": {
			backups: []testBackup{
				{"B", "D", time.Hour},
				{"B", "I", time.Hour},
				{"B", "L", time.Hour},
			},
			databases: databases(true),
			want: map[string]time.Duration{
				"app full": 10 * day,
				"app log":  10 * day,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			m.ExpectQuery(queryBackupDatabases).WillReturnRows(test.databases)
			expectBackups(m, 0, 900, test.backups...)

			assert.Equal(t, test.want, timesWithoutBackup(t, c))
		})
	}
}

// SQL Server drops fractions of a second from database_creation_date in backupset.
func TestCollector_BackupIdentity(t *testing.T) {
	local := func(hour, minute int) time.Time { return time.Date(2026, 11, 1, hour, minute, 0, 0, time.UTC) }
	created := local(1, 50)
	for name, test := range map[string]struct {
		created, finishedUTC, nowLocal, nowUTC time.Time
		want                                   time.Duration
	}{
		"created at 01:50 before fall back and backed up at 01:10 after": {
			created: created, finishedUTC: local(6, 10), nowLocal: local(1, 20), nowUTC: local(6, 20), want: 10 * time.Minute,
		},
		"backup in the second of creation": {
			created: created, finishedUTC: local(5, 50), nowLocal: local(2, 0), nowUTC: local(7, 0), want: 70 * time.Minute,
		},
		"renamed back to the original name": {
			created: local(1, 55), finishedUTC: local(5, 51), nowLocal: local(3, 0), nowUTC: local(8, 0), want: 65 * time.Minute,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			m.ExpectQuery(queryBackupDatabases).WillReturnRows(backupDatabaseRows().
				AddRow(5, "app", "A", test.created.Add(300*time.Millisecond), false, test.nowLocal, test.nowUTC))
			m.ExpectQuery(queryBackups).WillReturnRows(backupRows().AddRow(900, "A", created, "D", test.finishedUTC))
			assert.Equal(t, map[string]time.Duration{"app full": test.want}, timesWithoutBackup(t, c))
		})
	}
}

func TestCollector_BackupHistoryIsReadInParts(t *testing.T) {
	c, m := mockCollector(t)
	poll := func(after, lastID int64, backups ...testBackup) time.Duration {
		t.Helper()
		m.ExpectQuery(queryBackupDatabases).WillReturnRows(appDatabases())
		expectBackups(m, after, lastID, backups...)
		return timesWithoutBackup(t, c)["app full"]
	}
	assert.Equal(t, 30*time.Hour, poll(0, 900, testBackup{"A", "D", 30 * time.Hour}))
	assert.Equal(t, 30*time.Hour, poll(800, 900))
	assert.Equal(t, time.Hour, poll(800, 902, testBackup{"A", "D", time.Hour}))
	assert.Equal(t, time.Hour, poll(802, 902, testBackup{"A", "D", 2 * time.Hour}))
	m.ExpectQuery(queryBackupDatabases).WillReturnRows(appDatabases())
	expectBackups(m, 802, 40)
	expectBackups(m, 0, 40, testBackup{"A", "D", 50 * time.Hour})
	assert.Equal(t, time.Hour, timesWithoutBackup(t, c)["app full"], "purged backups still count")
	c.forgetOtherServer(serverStart.Add(time.Hour))
	assert.Equal(t, 70*time.Hour, poll(0, 5000, testBackup{"A", "D", 70 * time.Hour}), "server changed")
}

func TestCollector_BackupCatalogVisibility(t *testing.T) {
	c, m := mockCollector(t)
	other := func() *sqlmock.Rows {
		return backupDatabaseRows().
			AddRow(6, "other", "B", appCreated, false, backupNowLocal, backupNowUTC).
			AddRow(7, "model_msdb", "C", appCreated, false, backupNowLocal, backupNowUTC)
	}
	m.ExpectQuery(queryBackupDatabases).WillReturnRows(other())
	expectBackups(m, 0, 900, testBackup{"A", "I", time.Hour})
	assert.Equal(t, map[string]time.Duration{"other full": 240 * time.Hour}, timesWithoutBackup(t, c))

	// Another database becomes visible, with a backup outside the overlap.
	m.ExpectQuery(queryBackupDatabases).
		WillReturnRows(other().AddRow(5, "app", "A", appCreated, false, backupNowLocal, backupNowUTC))
	expectBackups(m, 0, 1000, testBackup{"A", "I", time.Hour}, testBackup{"A", "D", 2 * time.Hour})
	assert.Equal(
		t,
		map[string]time.Duration{
			"other full":       240 * time.Hour,
			"app full":         2 * time.Hour,
			"app differential": time.Hour,
		},
		timesWithoutBackup(t, c),
	)

	// READPAST now hides app through more than 100 backups. Resume from its own cursor.
	m.ExpectQuery(queryBackupDatabases).WillReturnRows(other())
	expectBackups(m, 900, 1500)
	timesWithoutBackup(t, c)
	m.ExpectQuery(queryBackupDatabases).WillReturnRows(appDatabases())
	expectBackups(m, 900, 1500, testBackup{"A", "L", time.Minute})
	assert.Equal(
		t,
		map[string]time.Duration{"app full": 2 * time.Hour, "app differential": time.Hour, "app log": time.Minute},
		timesWithoutBackup(t, c),
	)

	// Same ID, name and creation second, different database.
	m.ExpectQuery(queryBackupDatabases).
		WillReturnRows(backupDatabaseRows().AddRow(5, "app", "C", appCreated, false, backupNowLocal, backupNowUTC))
	expectBackups(m, 0, 1500, testBackup{"A", "D", time.Hour})
	assert.Equal(t, map[string]time.Duration{"app full": 240 * time.Hour}, timesWithoutBackup(t, c))
}

func TestCollector_BackupHistoryTimeout(t *testing.T) {
	for name, warm := range map[string]bool{"first read": false, "rescan": true} {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			if warm {
				m.ExpectQuery(queryBackupDatabases).WillReturnRows(appDatabases())
				expectBackups(m, 0, 502, testBackup{"A", "D", time.Hour})
				require.Equal(t, time.Hour, timesWithoutBackup(t, c)["app full"])
			}
			m.ExpectQuery(queryBackupDatabases).WillReturnRows(appDatabases())
			if warm {
				expectBackups(m, 402, 500)
			}
			m.ExpectQuery(queryBackups).WithArgs(sql.Named("after", int64(0))).WillReturnError(context.DeadlineExceeded)
			assert.Empty(t, timesWithoutBackup(t, c))

			// A real result queued before the skipped poll exposes even a swallowed optional-query error.
			m.ExpectQuery(queryBackupDatabases).WillReturnRows(appDatabases())
			expectBackups(m, 0, 900, testBackup{"A", "D", 3 * time.Hour})
			assert.Empty(t, timesWithoutBackup(t, c))
			c.forgetOtherServer(serverStart)
			assert.Equal(t, 3*time.Hour, timesWithoutBackup(t, c)["app full"], "a different server has no backoff")
		})
	}
}

func TestCollector_BackupHistoryFailureLeavesGap(t *testing.T) {
	c, m := mockCollector(t)
	m.ExpectQuery(queryBackupDatabases).WillReturnRows(appDatabases())
	m.ExpectQuery(queryBackups).WillReturnError(errors.New("permission denied"))
	assert.Empty(t, timesWithoutBackup(t, c))
	m.ExpectQuery(queryBackupDatabases).WillReturnRows(appDatabases())
	m.ExpectQuery(queryBackups).WillReturnRows(backupRows().AddRow(900, "A", appCreated, "D", backupNowUTC).
		AddRow(900, "A", appCreated, "I", "unreadable"))
	assert.Empty(t, timesWithoutBackup(t, c))
	m.ExpectQuery(queryBackupDatabases).WillReturnRows(appDatabases())
	expectBackups(m, 0, 901, testBackup{"A", "D", time.Hour})
	assert.Equal(t, time.Hour, timesWithoutBackup(t, c)["app full"])
}

func TestCollector_BackupSupport(t *testing.T) {
	c, m := mockCollector(t)
	m.ExpectQuery(queryBackupDatabases).WillReturnRows(appDatabases())
	expectBackups(m, 0, 900, testBackup{"A", "D", time.Hour})
	c.refreshServerInfo("10.50.6000", 3)
	assert.Empty(t, timesWithoutBackup(t, c))
	c.refreshServerInfo("16.0", engineEditionAzureSQLManagedInstance)
	assert.Empty(t, timesWithoutBackup(t, c))
	c.refreshServerInfo("11.0", 3)
	assert.Equal(t, time.Hour, timesWithoutBackup(t, c)["app full"])
}
