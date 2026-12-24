// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

const tempdbID = 2

// ioTotals counts the I/O operations of a kind, and the time that sessions waited for them, since the
// start of the server.
type ioTotals struct {
	operations int64
	stallMS    int64
}

// databaseIO has the totals of the data files and of the log files.
type databaseIO struct {
	dataRead, dataWrite ioTotals
	logRead, logWrite   ioTotals
}

// databaseIOHistory keeps the totals of the previous collection. The latency of the I/O in between
// is a ratio of two differences, which a chart cannot calculate from the totals.
type databaseIOHistory struct {
	serverStart time.Time
	databases   map[string]databaseIO
}

func (c *Collector) collectDatabaseIO(ctx context.Context) error {
	previous := c.databaseIO
	current := databaseIOHistory{
		databases: make(map[string]databaseIO),
	}
	err := c.queryRows(ctx, queryDatabaseIO, "database IO", func(rows *sql.Rows) error {
		var id int64
		var database string
		var start time.Time
		var io databaseIO
		err := rows.Scan(&id, &database, &start,
			&io.dataRead.operations, &io.dataRead.stallMS,
			&io.dataWrite.operations, &io.dataWrite.stallMS,
			&io.logRead.operations, &io.logRead.stallMS,
			&io.logWrite.operations, &io.logWrite.stallMS,
		)
		if err != nil {
			return err
		}
		if !isWorkloadDatabase(database) {
			return nil
		}
		current.serverStart = start
		current.databases[database] = io

		labels := c.metrics.databaseLabels(database)
		if id != tempdbID { // the stall chart has only user databases
			m := &c.metrics.database
			m.ioStallRead.ObserveTotal(float64(io.dataRead.stallMS+io.logRead.stallMS), labels)
			m.ioStallWrite.ObserveTotal(float64(io.dataWrite.stallMS+io.logWrite.stallMS), labels)
		}
		var before *databaseIO
		if start.Equal(previous.serverStart) {
			if io, ok := previous.databases[database]; ok {
				before = &io
			}
		}
		c.writeDatabaseIO(labels, before, io)
		return nil
	})
	if err != nil {
		return err
	}

	c.databaseIO = current
	return nil
}

func (c *Collector) writeDatabaseIO(labels metrix.LabelSet, before *databaseIO, now databaseIO) {
	m := &c.metrics.database
	m.ioOperations.dataRead.ObserveTotal(float64(now.dataRead.operations), labels)
	m.ioOperations.dataWrite.ObserveTotal(float64(now.dataWrite.operations), labels)
	m.ioOperations.logRead.ObserveTotal(float64(now.logRead.operations), labels)
	m.ioOperations.logWrite.ObserveTotal(float64(now.logWrite.operations), labels)

	if before == nil {
		return
	}
	for _, latency := range []struct {
		metric      metrix.SnapshotGauge
		before, now ioTotals
	}{
		{m.ioLatency.dataRead, before.dataRead, now.dataRead},
		{m.ioLatency.dataWrite, before.dataWrite, now.dataWrite},
		{m.ioLatency.logRead, before.logRead, now.logRead},
		{m.ioLatency.logWrite, before.logWrite, now.logWrite},
	} {
		if ms, ok := averageLatency(latency.before, latency.now); ok {
			latency.metric.Observe(ms, labels)
		}
	}
}

// averageLatency returns the milliseconds per operation between two reads of the totals. There is no
// value when nothing was read or written, or when the totals went back. They do when the server closes
// a database and opens it again, or when another database gets its name.
func averageLatency(before, now ioTotals) (float64, bool) {
	operations := now.operations - before.operations
	stallMS := now.stallMS - before.stallMS
	if operations <= 0 || stallMS < 0 {
		return 0, false
	}
	return float64(stallMS) / float64(operations), true
}
