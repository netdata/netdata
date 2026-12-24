// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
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

// Backups that end at the same time can appear out of order, so a collection reads the last rows of
// the previous one again.
const backupHistoryOverlap = 100

// backupHistory has the latest backups that this server took. The history in msdb can have hundreds of
// thousands of rows, so a collection reads only the new ones.
type backupHistory struct {
	serverStart time.Time
	lastID      int64
	latest      map[backupKey]backupTime
}

type backupKey struct {
	databaseID int64
	kind       string
}

// backupTime is the end of a backup. The creation of a database is recorded only in local time, so the
// local time tells which of the two came first.
type backupTime struct{ local, utc time.Time }

// collectBackups leaves a gap when the history cannot be read.
func (c *Collector) collectBackups(ctx context.Context) {
	if err := runInOrder(ctx, c.readBackups, c.collectTimeWithoutBackup); err != nil && ctx.Err() == nil {
		c.Limit("mssql:backups", 1, time.Hour).Warningf("%v", err)
	}
}

// readBackups adds the new part of the history. It reads all of it when the server is another one or
// was restarted, and when the last rows are gone. Backups that were deleted from the history still count.
func (c *Collector) readBackups(ctx context.Context) error {
	known := c.backups
	after := max(0, known.lastID-backupHistoryOverlap)
	added, err := c.queryBackupsAfter(ctx, after)
	if err != nil {
		return err
	}

	sameServer := added.serverStart.Equal(known.serverStart)
	if after > 0 && (!sameServer || added.lastID < known.lastID) {
		if added, err = c.queryBackupsAfter(ctx, 0); err != nil {
			return err
		}
	}
	if sameServer {
		for key, backup := range known.latest {
			added.add(key, backup)
		}
	}
	c.backups = added
	return nil
}

func (c *Collector) queryBackupsAfter(ctx context.Context, id int64) (backupHistory, error) {
	history := backupHistory{
		latest: make(map[backupKey]backupTime),
	}
	err := c.queryRows(ctx, queryBackups, "backup history", func(rows *sql.Rows) error {
		var databaseID sql.NullInt64 // null for a database that is gone
		var kind sql.NullString
		var local, utc sql.NullTime
		err := rows.Scan(&history.serverStart, &history.lastID, &databaseID, &kind, &local, &utc)
		if err != nil {
			return err
		}
		if databaseID.Valid && kind.Valid && local.Valid && utc.Valid {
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
