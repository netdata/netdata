// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

const (
	// Backups that finish together can enter the history out of order.
	backupHistoryOverlap    = 100
	backupHistoryRetryDelay = time.Hour
)

// The cursor covers only the databases visible during a successful read. READPAST,
// permissions or AUTO_CLOSE can hide a database for longer than the overlap.
type backupHistory struct {
	byID    map[int64]databaseBackups
	lastID  int64
	retryAt time.Time
}

type backupIdentity struct {
	name    string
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

	after := max(0, c.backups.lastID-backupHistoryOverlap)
	dbs, err := c.queryBackupsAfter(ctx, after)
	if err == nil && after > 0 && c.backups.needsRescan(dbs, after) {
		dbs, err = c.queryBackupsAfter(ctx, 0)
	}
	if err != nil {
		if ctx.Err() == nil {
			// Even an incremental read can cover the entire retained history.
			if errors.Is(err, context.DeadlineExceeded) {
				c.backups.retryAt = time.Now().Add(backupHistoryRetryDelay)
			}
			c.Limit("mssql:backups", 1, time.Hour).Warningf("%v", err)
		}
		return
	}

	if c.backups.byID == nil {
		c.backups.byID = make(map[int64]databaseBackups)
	}
	for i := range dbs {
		db := &dbs[i]
		c.backups.lastID = db.backups.through
		c.backups.byID[db.id] = db.backups
		c.writeTimeWithoutBackup(db)
	}
}

func (h *backupHistory) needsRescan(dbs []backupDatabase, after int64) bool {
	for i := range dbs {
		db := &dbs[i]
		prev := h.byID[db.id]
		if db.backups.through < h.lastID || prev.identity != db.backups.identity || prev.through < after {
			return true
		}
	}
	return false
}

func (c *Collector) queryBackupsAfter(ctx context.Context, after int64) ([]backupDatabase, error) {
	var dbs []backupDatabase
	var scanErr error
	err := c.queryRows(ctx, queryBackups, "backup history", func(rows *sql.Rows) error {
		var db backupDatabase
		var full, differential, log sql.NullTime
		b := &db.backups
		key := &b.identity
		if err := rows.Scan(&db.id, &key.name, &key.guid, &key.created,
			&db.hasLogBackups, &db.nowLocal, &db.nowUTC, &b.through,
			&full, &differential, &log); err != nil {
			scanErr = err // never advance a checkpoint past an unreadable backup
			return err
		}
		if !isWorkloadDatabase(key.name) {
			return nil
		}
		// Cleaning up msdb doesn't undo a backup we've already seen.
		if prev := c.backups.byID[db.id]; prev.identity == *key {
			b.full, b.differential, b.log = prev.full, prev.differential, prev.log
		}
		if full.Time.After(b.full) {
			b.full = full.Time
		}
		if differential.Time.After(b.differential) {
			b.differential = differential.Time
		}
		if log.Time.After(b.log) {
			b.log = log.Time
		}
		dbs = append(dbs, db)
		return nil
	}, sql.Named("after", after))
	return dbs, errors.Join(err, scanErr)
}

func (c *Collector) writeTimeWithoutBackup(db *backupDatabase) {
	m := &c.metrics.database.withoutBackup
	labels := c.metrics.databaseLabels(db.backups.identity.name)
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
