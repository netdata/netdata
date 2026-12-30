// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

const tempdbID = 2

// maxIOBaselineAge is how many cycles old the baseline of the I/O rates can be. After a longer gap, the average of the
// whole gap would look like the activity of the last interval.
const maxIOBaselineAge = 3

type databaseIO struct {
	id       int64
	sampleMS int64 // SQL Server's monotonic clock
	files    map[int64]fileIO
}

type fileIO struct {
	guid, handle sql.NullString
	kind         int
	read, write  ioTotals
}

type ioTotals struct {
	operations int64
	stallMS    int64
}

func (c *Collector) collectDatabaseIO(ctx context.Context) error {
	current, err := c.readDatabaseIO(ctx)
	if err != nil {
		return err
	}
	if c.cyclesSinceIO > maxIOBaselineAge {
		c.databaseIO = nil
	}
	c.writeDatabaseIO(current)
	c.databaseIO, c.cyclesSinceIO = current, 0
	return nil
}

// databaseFile identifies a file. SQL Server uses the IDs again for other databases and files.
type databaseFile struct{ database, file int64 }

// A database can keep its name while files are replaced or removed. Summing lifetime
// counters in SQL would hide resets behind activity on other files.
func (c *Collector) readDatabaseIO(ctx context.Context) (map[string]*databaseIO, error) {
	files := make(map[databaseFile]fileIO) // without the I/O
	err := c.queryRows(ctx, queryDatabaseFiles, "database files", func(rows *sql.Rows) error {
		var id databaseFile
		var f fileIO
		if err := rows.Scan(&id.database, &id.file, &f.guid, &f.kind); err != nil {
			return err
		}
		files[id] = f
		return nil
	})
	if err != nil {
		return nil, err
	}

	current := make(map[string]*databaseIO)
	err = c.queryRows(ctx, queryDatabaseIO, "database IO", func(rows *sql.Rows) error {
		var id databaseFile
		var name string
		var sampleMS int64
		var io fileIO
		err := rows.Scan(&id.database, &name, &sampleMS, &id.file, &io.handle,
			&io.read.operations, &io.read.stallMS, &io.write.operations, &io.write.stallMS)
		if err != nil {
			return err
		}
		f, ok := files[id]
		if !ok || !isWorkloadDatabase(name) { // the file can be newer than the list
			return nil
		}
		f.handle, f.read, f.write = io.handle, io.read, io.write
		db := current[name]
		if db == nil {
			db = &databaseIO{
				id:       id.database,
				sampleMS: sampleMS,
				files:    make(map[int64]fileIO),
			}
			current[name] = db
		}
		db.sampleMS = max(db.sampleMS, sampleMS)
		db.files[id.file] = f
		return nil
	})
	return current, err
}

func (c *Collector) writeDatabaseIO(current map[string]*databaseIO) {
	m := &c.metrics.database
	for name, db := range current {
		labels := c.metrics.databaseLabels(name)
		if db.id != tempdbID {
			// Preserve the original stall chart's cumulative totals for user databases.
			var read, write int64
			for _, f := range db.files {
				read += f.read.stallMS
				write += f.write.stallMS
			}
			m.ioStallRead.ObserveTotal(float64(read), labels)
			m.ioStallWrite.ObserveTotal(float64(write), labels)
		}
		// An explicit empty frame prevents interpolation over a completely idle interval.
		rates, latencies := db.interval(c.databaseIO[name])
		m.ioOperations.ObservePoint(metrix.MeasureSetPoint{
			Values: rates[:],
		}, labels)
		m.ioLatency.ObservePoint(metrix.MeasureSetPoint{
			Values: latencies[:],
		}, labels)
	}
}

// Both charts cover the same pair of successful reads. Fields are in measure set order:
// data reads and writes, then log reads and writes.
func (db *databaseIO) interval(prev *databaseIO) (rates, latencies [4]float64) {
	for i := range rates {
		rates[i], latencies[i] = math.NaN(), math.NaN()
	}
	if prev == nil || prev.id != db.id || db.sampleMS <= prev.sampleMS || len(prev.files) != len(db.files) {
		return
	}
	var changes [4]ioTotals
	for id, f := range db.files {
		old, ok := prev.files[id]
		if !ok || f.guid != old.guid || f.handle != old.handle || f.kind != old.kind {
			return
		}
		offset := 0
		if f.kind == 1 { // log file
			offset = 2
		}
		if !changes[offset].addDelta(old.read, f.read) || !changes[offset+1].addDelta(old.write, f.write) {
			return
		}
	}
	seconds := float64(db.sampleMS-prev.sampleMS) / 1000
	for i, change := range changes {
		rates[i] = float64(change.operations) / seconds
		if change.operations > 0 {
			latencies[i] = float64(change.stallMS) / float64(change.operations)
		}
	}
	return
}

func (sum *ioTotals) addDelta(old, now ioTotals) bool {
	if now.operations < old.operations || now.stallMS < old.stallMS {
		return false
	}
	sum.operations += now.operations - old.operations
	sum.stallMS += now.stallMS - old.stallMS
	return true
}
