// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"errors"
	"math"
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
	byID map[int64]databaseBackups
	// Previously charted names, marked true by the current database inventory.
	charts  map[string]bool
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
		(info.majorVersion != 0 && info.majorVersion < majorVersion2012) {
		return
	}

	if time.Now().Before(c.backups.retryAt) {
		c.writeBackupGaps(nil)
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
			c.writeBackupGaps(nil)
		}
		return
	}

	if c.backups.byID == nil {
		c.backups.byID = make(map[int64]databaseBackups)
		c.backups.charts = make(map[string]bool)
	}
	c.writeBackupGaps(dbs)
	for i := range dbs {
		db := &dbs[i]
		c.backups.lastID = db.backups.through
		c.backups.byID[db.id] = db.backups
		c.backups.charts[db.backups.identity.name] = false
		c.writeTimeWithoutBackup(db)
	}
}

// The Agent can interpolate across a missing update. Send an explicit gap while a
// charted database is in the catalog and once more when it disappears.
func (c *Collector) writeBackupGaps(dbs []backupDatabase) {
	charts := c.backups.charts
	for i := range dbs {
		delete(charts, dbs[i].backups.identity.name)
	}
	for name, present := range charts {
		c.metrics.database.withoutBackup.full.ObservePoint(metrix.MeasureSetPoint{
			Values: []float64{math.NaN()},
		}, c.metrics.databaseLabels(name))
		if present {
			charts[name] = false
		} else {
			delete(charts, name)
		}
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
	seconds := func(finished time.Time) float64 {
		age := db.nowUTC.Sub(finished)
		if finished.IsZero() {
			age = db.nowLocal.Sub(db.backups.identity.created)
		}
		return max(0, age.Truncate(time.Second).Seconds())
	}
	m.full.ObservePoint(metrix.MeasureSetPoint{
		Values: []float64{seconds(db.backups.full)},
	}, labels)
	if !db.backups.differential.IsZero() {
		m.differential.Observe(seconds(db.backups.differential), labels)
	}
	if db.hasLogBackups {
		m.log.Observe(seconds(db.backups.log), labels)
	}
}
