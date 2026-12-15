// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"strings"
)

func (c *Collector) collectDatabases(ctx context.Context) error {
	return runInOrder(ctx,
		c.collectDatabaseCounters,
		c.collectDatabaseSize,
		c.collectDatabaseStatus,
		c.collectDatabaseIOStall,
		c.collectDatabaseLogGrowths,
		c.collectDatabaseLogCounters,
	)
}

// isWorkloadDatabase reports whether a database gets charts. SQL Server keeps internal
// databases under the model_ prefix.
func isWorkloadDatabase(name string) bool {
	name = strings.TrimSpace(name)
	return name != "" && !strings.HasPrefix(name, "model_")
}

func (c *Collector) collectDatabaseCounters(ctx context.Context) error {
	m := &c.metrics.database
	return c.queryInstanceCounters(ctx, queryDatabaseCounters, "database counters",
		func(database, counter string, value int64) {
			if !isWorkloadDatabase(database) {
				return
			}
			labels := c.metrics.databaseLabels(database)
			switch counter {
			case "Active Transactions":
				m.activeTransactions.Observe(float64(value), labels)
			case "Transactions/sec":
				m.transactions.ObserveTotal(float64(value), labels)
			case "Write Transactions/sec":
				m.writeTransactions.ObserveTotal(float64(value), labels)
			case "Backup/Restore Throughput/sec":
				m.backupRestoreThroughput.ObserveTotal(float64(value), labels)
			case "Log Bytes Flushed/sec":
				m.logFlushed.ObserveTotal(float64(value), labels)
			case "Log Flushes/sec":
				m.logFlushes.ObserveTotal(float64(value), labels)
			}
		})
}

func (c *Collector) collectDatabaseSize(ctx context.Context) error {
	return c.queryRows(ctx, queryDatabaseSize, "database size", func(rows *sql.Rows) error {
		var database string
		var size int64
		if err := rows.Scan(&database, &size); err != nil {
			return err
		}
		if isWorkloadDatabase(database) {
			c.metrics.database.dataFileSize.Observe(float64(size), c.metrics.databaseLabels(database))
		}
		return nil
	})
}

func (c *Collector) collectDatabaseStatus(ctx context.Context) error {
	m := &c.metrics.database
	return c.queryRows(ctx, queryDatabaseStatus, "database status", func(rows *sql.Rows) error {
		var database string
		var state int64
		var readOnly bool
		if err := rows.Scan(&database, &state, &readOnly); err != nil {
			return err
		}
		if !isWorkloadDatabase(database) {
			return nil
		}

		accessMode := "read_write"
		if readOnly {
			accessMode = "read_only"
		}
		labels := c.metrics.databaseLabels(database)
		m.state.ObserveStateSet(databaseStates.point(state), labels)
		m.accessMode.ObserveStateSet(activeState(accessMode), labels)
		return nil
	})
}

func (c *Collector) collectDatabaseIOStall(ctx context.Context) error {
	m := &c.metrics.database
	return c.queryRows(ctx, queryDatabaseIOStall, "IO stall", func(rows *sql.Rows) error {
		var database string
		var readMS, writeMS int64
		if err := rows.Scan(&database, &readMS, &writeMS); err != nil {
			return err
		}
		if isWorkloadDatabase(database) {
			labels := c.metrics.databaseLabels(database)
			m.ioStallRead.ObserveTotal(float64(readMS), labels)
			m.ioStallWrite.ObserveTotal(float64(writeMS), labels)
		}
		return nil
	})
}

func (c *Collector) collectDatabaseLogGrowths(ctx context.Context) error {
	return c.queryRows(ctx, queryDatabaseLogGrowths, "log growths", func(rows *sql.Rows) error {
		var database string
		var growths int64
		if err := rows.Scan(&database, &growths); err != nil {
			return err
		}
		if isWorkloadDatabase(database) {
			c.metrics.database.logGrowths.ObserveTotal(float64(growths), c.metrics.databaseLabels(database))
		}
		return nil
	})
}

const (
	counterLogFileSize     = "Log File(s) Size (KB)"
	counterLogFileUsedSize = "Log File(s) Used Size (KB)"
	counterLogTruncations  = "Log Truncations"
	counterLogShrinks      = "Log Shrinks"
)

func (c *Collector) collectDatabaseLogCounters(ctx context.Context) error {
	databases := make(map[string]map[string]int64) // database -> counter -> value
	err := c.queryInstanceCounters(ctx, queryDatabaseLogCounters, "database log counters",
		func(database, counter string, value int64) {
			if database == "" || value < 0 {
				return
			}
			if databases[database] == nil {
				databases[database] = make(map[string]int64)
			}
			databases[database][counter] = value
		})
	if err != nil {
		return err
	}

	for database, counters := range databases {
		c.writeDatabaseLogCounters(database, counters)
	}
	return nil
}

func (c *Collector) writeDatabaseLogCounters(database string, counters map[string]int64) {
	m := &c.metrics.database
	labels := c.metrics.databaseLabels(database)

	if v, ok := counters[counterLogTruncations]; ok {
		m.logTruncations.ObserveTotal(float64(v), labels)
	}
	if v, ok := counters[counterLogShrinks]; ok {
		m.logShrinks.ObserveTotal(float64(v), labels)
	}

	sizeKB := counters[counterLogFileSize]
	usedKB, ok := counters[counterLogFileUsedSize]
	if !ok || sizeKB == 0 {
		return
	}
	m.logSizeUsed.Observe(float64(usedKB)*1024, labels)
	m.logSizeFree.Observe(float64(max(sizeKB-usedKB, 0))*1024, labels)
	m.logPercentUsed.Observe(float64(usedKB*10000/sizeKB), labels) // hundredths of a percent
}
