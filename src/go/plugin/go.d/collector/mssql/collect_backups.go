// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const (
	// Backups that finish together can enter the history out of order.
	backupHistoryOverlap    = 100
	backupHistoryRetryDelay = time.Hour
	// Tolerate temporary omissions by READPAST or AUTO_CLOSE, but stop
	// sending gaps for databases that leave the query's scope.
	backupRetireAfterMisses = 3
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

func (c *Collector) collectBackups(ctx context.Context) error {
	if !c.hasBackupHistory() {
		return nil
	}
	if time.Now().Before(c.backups.retryAt) {
		c.missBackups()
		return nil
	}
	dbs, err := c.readBackups(ctx)
	if err != nil {
		return err
	}

	defer c.metrics.database.withoutBackup.full.EndPoll(backupRetireAfterMisses)
	if len(dbs) == 0 {
		return nil
	}
	if c.backups.byID == nil {
		c.backups.byID = make(map[int64]databaseBackups)
	}
	// All rows carry the same high-water mark from msdb.
	c.backups.lastID = dbs[0].backups.through
	for i := range dbs {
		db := &dbs[i]
		c.backups.byID[db.id] = db.backups
		c.writeTimeWithoutBackup(db)
	}
	return nil
}

// Managed Instance doesn't expose a complete history. replica_id requires 2012.
func (c *Collector) hasBackupHistory() bool {
	info := c.currentServerInfo()
	return !info.AzureSQLManagedInstance && (info.MajorVersion == 0 || info.MajorVersion >= majorVersion2012)
}

// missBackups marks the known online databases as unavailable while the backup history cannot be read.
func (c *Collector) missBackups() {
	if !c.hasBackupHistory() {
		return
	}
	full := c.metrics.database.withoutBackup.full
	if c.userDatabases == nil { // the databases of this server are not known yet
		full.EndListing(false)
		return
	}
	for _, database := range c.onlineDatabases {
		if db := label("database", database); full.Known(db.Value) {
			full.Add(db.Value, nil, db)
		}
	}
	full.EndPoll(backupRetireAfterMisses)
}

func (c *Collector) readBackups(ctx context.Context) ([]backupDatabase, error) {
	if err := c.checkBackupAccess(ctx); err != nil {
		return nil, err
	}
	after := max(0, c.backups.lastID-backupHistoryOverlap)
	for {
		dbs, err := c.queryBackupsAfter(ctx, after)
		if err != nil {
			return nil, err
		}
		if c.backups.reconcile(dbs, after) {
			return dbs, nil
		}
		// Only an incremental read can be incomplete. Retry once with all history.
		after = 0
	}
}

// checkBackupAccess returns an error when the login cannot read the backup history.
func (c *Collector) checkBackupAccess(ctx context.Context) error {
	var history bool
	err := c.queryRow(ctx, queryBackupAccess, "backup history permissions", &history)
	if err == nil && !history {
		err = errors.New("backup ages will be unavailable: " +
			"the login has no SELECT permission on msdb.dbo.backupset or msdb.dbo.restorehistory")
	}
	return err
}

// reconcile merges earlier timestamps into the query result without changing the
// cache. A false result means the entire batch needs a full read.
func (h *backupHistory) reconcile(dbs []backupDatabase, after int64) bool {
	for i := range dbs {
		b := &dbs[i].backups
		prev := h.byID[dbs[i].id]
		sameDatabase := prev.identity == b.identity
		if after > 0 && (!sameDatabase || prev.through < after || b.through < h.lastID) {
			return false
		}
		if !sameDatabase {
			continue
		}
		// Purging history from msdb does not undo a backup we observed.
		if prev.full.After(b.full) {
			b.full = prev.full
		}
		if prev.differential.After(b.differential) {
			b.differential = prev.differential
		}
		if prev.log.After(b.log) {
			b.log = prev.log
		}
	}
	return true
}

func (c *Collector) queryBackupsAfter(ctx context.Context, after int64) ([]backupDatabase, error) {
	var dbs []backupDatabase
	var scanErr error
	started := time.Now()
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
		b.full, b.differential, b.log = full.Time, differential.Time, log.Time
		dbs = append(dbs, db)
		return nil
	}, sql.Named("after", after))
	// Even an incremental read can cover the entire retained history. Measure the time, because the
	// error does not name the deadline when the server is slow to cancel the query.
	if err != nil && ctx.Err() == nil && time.Since(started) >= c.Timeout.Duration() {
		c.backups.retryAt = time.Now().Add(backupHistoryRetryDelay)
		err = fmt.Errorf("backup history query took longer than %s, next attempt in %s: %w",
			c.Timeout.Duration(), backupHistoryRetryDelay, err)
	}
	return dbs, errors.Join(err, scanErr)
}

func (c *Collector) writeTimeWithoutBackup(db *backupDatabase) {
	m := &c.metrics.database.withoutBackup
	database := label("database", db.backups.identity.name)
	seconds := func(finished time.Time) float64 {
		age := db.nowUTC.Sub(finished)
		if finished.IsZero() {
			age = db.nowLocal.Sub(db.backups.identity.created)
		}
		return max(0, age.Truncate(time.Second).Seconds())
	}
	m.full.Add(database.Value, map[string]float64{"full": seconds(db.backups.full)}, database)
	if db.backups.differential.IsZero() && !db.hasLogBackups {
		return
	}
	labels := c.metrics.meter.LabelSet(database)
	if !db.backups.differential.IsZero() {
		m.differential.Observe(seconds(db.backups.differential), labels)
	}
	if db.hasLogBackups {
		m.log.Observe(seconds(db.backups.log), labels)
	}
}
