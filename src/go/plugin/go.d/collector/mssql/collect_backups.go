// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Values of backupset.type.
const (
	backupFull         = "D"
	backupDifferential = "I"
	backupLog          = "L"
)

const (
	// Backups that end at the same time can appear out of order, so a collection reads the last rows of
	// the previous one again.
	backupHistoryOverlap = 100

	// A history that nobody cleans up can be too large to read within the timeout. Trying it in every
	// collection would keep the server busy.
	backupHistoryRetryDelay = time.Hour
)

// backupHistory has the latest backups that this server took. The history in msdb can have hundreds of
// thousands of rows, so a collection reads only the new ones.
type backupHistory struct {
	lastID  int64
	latest  map[backupKey]backupTime // nil before the first read
	retryAt time.Time
}

type backupKey struct {
	databaseID int64
	kind       string
}

// backupTime is the end of a backup. The creation of a database is recorded only in local time, so the
// local time tells which of the two came first. Giving a database a new name counts as its creation.
type backupTime struct{ local, utc time.Time }

// collectBackups leaves a gap when the history cannot be read. In Azure SQL Managed Instance, Azure
// takes the backups, and Microsoft does not document that the history has all of them.
func (c *Collector) collectBackups(ctx context.Context) {
	if c.currentServerInfo().engineEdition == engineEditionAzureSQLManagedInstance ||
		time.Now().Before(c.backups.retryAt) {
		return
	}

	err := runInOrder(ctx, c.readBackups, c.collectTimeWithoutBackup)
	if err == nil || ctx.Err() != nil {
		return
	}
	if c.backups.latest == nil && errors.Is(err, context.DeadlineExceeded) {
		c.backups.retryAt = time.Now().Add(backupHistoryRetryDelay)
	}
	c.Limit("mssql:backups", 1, time.Hour).Warningf("%v", err)
}

// readBackups adds the new part of the history. It reads all of it again when the last rows are gone.
// Backups that were deleted from the history still count.
func (c *Collector) readBackups(ctx context.Context) error {
	known := c.backups
	after := max(0, known.lastID-backupHistoryOverlap)
	added, err := c.queryBackupsAfter(ctx, after)
	if err == nil && after > 0 && added.lastID < known.lastID {
		added, err = c.queryBackupsAfter(ctx, 0)
	}
	if err != nil {
		return err
	}

	for key, backup := range known.latest {
		added.add(key, backup)
	}
	c.backups = added
	return nil
}

func (c *Collector) queryBackupsAfter(ctx context.Context, id int64) (backupHistory, error) {
	history := backupHistory{
		latest: make(map[backupKey]backupTime),
	}
	err := c.queryRows(ctx, queryBackups, "backup history", func(rows *sql.Rows) error {
		// The columns of the backup are null when there is no new one.
		var databaseID sql.NullInt64
		var kind sql.NullString
		var local, utc sql.NullTime
		if err := rows.Scan(&history.lastID, &databaseID, &kind, &local, &utc); err != nil {
			return err
		}
		if databaseID.Valid {
			key := backupKey{
				databaseID: databaseID.Int64,
				kind:       strings.TrimSpace(kind.String),
			}
			history.add(key, backupTime{
				local: local.Time,
				utc:   utc.Time,
			})
		}
		return nil
	}, sql.Named("after", id))
	return history, err
}

func (h *backupHistory) add(key backupKey, backup backupTime) {
	if backup.utc.After(h.latest[key].utc) {
		h.latest[key] = backup
	}
}

func (c *Collector) collectTimeWithoutBackup(ctx context.Context) error {
	m := &c.metrics.database.withoutBackup
	return c.queryRows(ctx, queryBackupDatabases, "backup databases", func(rows *sql.Rows) error {
		var id int64
		var database string
		var hasLogBackups bool
		var created, nowLocal, nowUTC time.Time
		if err := rows.Scan(&id, &database, &created, &hasLogBackups, &nowLocal, &nowUTC); err != nil {
			return err
		}
		if !isWorkloadDatabase(database) {
			return nil
		}

		created = created.Truncate(time.Second) // like the end of a backup
		sinceCreation := nowLocal.Sub(created)
		// An older backup belongs to an earlier database with the same ID or name.
		sinceBackup := func(kind string) (time.Duration, bool) {
			backup, ok := c.backups.latest[backupKey{
				databaseID: id,
				kind:       kind,
			}]
			return nowUTC.Sub(backup.utc), ok && !backup.local.Before(created)
		}

		labels := c.metrics.databaseLabels(database)
		observe := func(metric metrix.SnapshotGauge, since time.Duration) {
			metric.Observe(max(0, since.Truncate(time.Second).Seconds()), labels)
		}
		since, ok := sinceBackup(backupFull)
		if !ok {
			since = sinceCreation
		}
		observe(m.full, since)
		if since, ok := sinceBackup(backupDifferential); ok { // many databases never have one
			observe(m.differential, since)
		}
		if hasLogBackups {
			since, ok := sinceBackup(backupLog)
			if !ok {
				since = sinceCreation
			}
			observe(m.log, since)
		}
		return nil
	})
}
