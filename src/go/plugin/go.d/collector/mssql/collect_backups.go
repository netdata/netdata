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

const (
	// Backups that finish together can enter the history out of order.
	backupHistoryOverlap    = 100
	backupHistoryRetryDelay = time.Hour
)

// The checkpoint belongs to the databases seen during a read. A catalog permission change
// or READPAST can temporarily hide one of them. Keep one entry per SQL Server database ID,
// including the last known backups when a cleanup job removes them from msdb.
type backupHistory struct {
	byID    map[int64]databaseBackups
	retryAt time.Time
}

type backupIdentity struct {
	guid    string
	created time.Time
}

type databaseBackups struct {
	identity                backupIdentity
	through                 int64
	full, differential, log time.Time
}

type backupDatabase struct {
	id               int64
	name             string
	hasLogBackups    bool
	nowLocal, nowUTC time.Time
	backups          databaseBackups
}

func (c *Collector) collectBackups(ctx context.Context) {
	info := c.currentServerInfo()
	// Managed Instance doesn't expose a complete history. replica_id requires 2012.
	if info.engineEdition == engineEditionAzureSQLManagedInstance ||
		(info.majorVersion != 0 && info.majorVersion < majorVersion2012) ||
		time.Now().Before(c.backups.retryAt) {
		return
	}
	if err := c.readBackups(ctx); err != nil && ctx.Err() == nil {
		c.Limit("mssql:backups", 1, time.Hour).Warningf("%v", err)
	}
}

// Use one history read for all eligible databases, starting at the earliest checkpoint.
// A previously unseen database needs the whole history even if another one's cursor advanced.
func (c *Collector) readBackups(ctx context.Context) error {
	dbs := make(map[backupIdentity]*backupDatabase)
	var earliest, latest int64
	err := c.queryRows(ctx, queryBackupDatabases, "backup databases", func(rows *sql.Rows) error {
		var db backupDatabase
		var key backupIdentity
		err := rows.Scan(&db.id, &db.name, &key.guid, &key.created, &db.hasLogBackups, &db.nowLocal, &db.nowUTC)
		if err != nil {
			return err
		}
		if !isWorkloadDatabase(db.name) {
			return nil
		}
		key.created = key.created.Truncate(time.Second)
		db.backups = c.backups.byID[db.id]
		if db.backups.identity != key {
			db.backups = databaseBackups{
				identity: key,
			}
		}
		if len(dbs) == 0 || db.backups.through < earliest {
			earliest = db.backups.through
		}
		latest = max(latest, db.backups.through)
		dbs[key] = &db
		return nil
	})
	if err != nil || len(dbs) == 0 {
		return err
	}
	after := max(0, earliest-backupHistoryOverlap)
	lastID, err := c.queryBackupsAfter(ctx, dbs, after)
	if err == nil && after > 0 && lastID < latest {
		after = 0
		lastID, err = c.queryBackupsAfter(ctx, dbs, after)
	}
	if err != nil {
		// Expensive full reads can also happen after history cleanup or a visibility change.
		if after == 0 && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			c.backups.retryAt = time.Now().Add(backupHistoryRetryDelay)
		}
		return err
	}
	if c.backups.byID == nil {
		c.backups.byID = make(map[int64]databaseBackups)
	}
	for _, db := range dbs {
		db.backups.through = lastID
		c.backups.byID[db.id] = db.backups
		c.writeTimeWithoutBackup(db)
	}
	return nil
}

func (c *Collector) queryBackupsAfter(
	ctx context.Context,
	dbs map[backupIdentity]*backupDatabase,
	after int64,
) (int64, error) {
	var lastID int64
	var scanErr error
	err := c.queryRows(ctx, queryBackups, "backup history", func(rows *sql.Rows) error {
		// The outer join supplies just the cursor when no backup matched.
		var guid, kind sql.NullString
		var created, finished sql.NullTime
		if err := rows.Scan(&lastID, &guid, &created, &kind, &finished); err != nil {
			scanErr = err // an unreadable backup must not advance any checkpoint
			return err
		}
		db := dbs[backupIdentity{
			guid:    guid.String,
			created: created.Time,
		}]
		if db == nil {
			return nil
		}
		var stamp *time.Time
		switch strings.TrimSpace(kind.String) {
		case "D":
			stamp = &db.backups.full
		case "I":
			stamp = &db.backups.differential
		case "L":
			stamp = &db.backups.log
		default:
			return nil
		}
		if finished.Time.After(*stamp) {
			*stamp = finished.Time
		}
		return nil
	}, sql.Named("after", after))
	return lastID, errors.Join(err, scanErr)
}

func (c *Collector) writeTimeWithoutBackup(db *backupDatabase) {
	m := &c.metrics.database.withoutBackup
	labels := c.metrics.databaseLabels(db.name)
	observe := func(metric metrix.SnapshotGauge, finished time.Time) {
		age := db.nowUTC.Sub(finished)
		if finished.IsZero() {
			age = db.nowLocal.Sub(db.backups.identity.created)
		}
		metric.Observe(max(0, age.Truncate(time.Second).Seconds()), labels)
	}
	observe(m.full, db.backups.full)
	if !db.backups.differential.IsZero() {
		observe(m.differential, db.backups.differential)
	}
	if db.hasLogBackups {
		observe(m.log, db.backups.log)
	}
}
