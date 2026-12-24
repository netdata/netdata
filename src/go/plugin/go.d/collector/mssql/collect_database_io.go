// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"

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

// collectDatabaseIO keeps the totals for the next collection. The latency of the I/O in between is a
// ratio of two differences, which a chart cannot calculate from the totals.
func (c *Collector) collectDatabaseIO(ctx context.Context) error {
	totals := make(map[string]databaseIO)
	err := c.queryRows(ctx, queryDatabaseIO, "database IO", func(rows *sql.Rows) error {
		var id int64
		var database string
		var io databaseIO
		err := rows.Scan(&id, &database,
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
		totals[database] = io

		labels := c.metrics.databaseLabels(database)
		if id != tempdbID { // the stall chart has only user databases
			m := &c.metrics.database
			m.ioStallRead.ObserveTotal(float64(io.dataRead.stallMS+io.logRead.stallMS), labels)
			m.ioStallWrite.ObserveTotal(float64(io.dataWrite.stallMS+io.logWrite.stallMS), labels)
		}
		c.writeIOOperations(labels, io)
		if before, ok := c.databaseIO[database]; ok {
			c.writeIOLatency(labels, before, io)
		}
		return nil
	})
	if err != nil {
		return err
	}

	c.databaseIO = totals
	return nil
}

func (c *Collector) writeIOOperations(labels metrix.LabelSet, io databaseIO) {
	m := &c.metrics.database.ioOperations
	m.dataRead.ObserveTotal(float64(io.dataRead.operations), labels)
	m.dataWrite.ObserveTotal(float64(io.dataWrite.operations), labels)
	m.logRead.ObserveTotal(float64(io.logRead.operations), labels)
	m.logWrite.ObserveTotal(float64(io.logWrite.operations), labels)
}

func (c *Collector) writeIOLatency(labels metrix.LabelSet, before, now databaseIO) {
	m := &c.metrics.database.ioLatency
	for _, latency := range []struct {
		metric      metrix.SnapshotGauge
		before, now ioTotals
	}{
		{m.dataRead, before.dataRead, now.dataRead},
		{m.dataWrite, before.dataWrite, now.dataWrite},
		{m.logRead, before.logRead, now.logRead},
		{m.logWrite, before.logWrite, now.logWrite},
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
