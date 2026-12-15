// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

const (
	maxKBToBytes        = int64(1<<63-1) / 1024
	maxKBToCentiPercent = int64(1<<63-1) / 10000
)

func (c *Collector) collectDatabaseMetrics(ctx context.Context) error {
	if err := c.collectDatabaseCounters(ctx); err != nil {
		return err
	}
	if err := c.collectLockStatsByResourceType(ctx); err != nil {
		return err
	}
	if err := c.collectDatabaseSize(ctx); err != nil {
		return err
	}
	if err := c.collectDatabaseStatus(ctx); err != nil {
		return err
	}
	// Collect I/O stall and log growth metrics per database
	if err := c.collectIOStall(ctx); err != nil {
		return err
	}
	if err := c.collectLogGrowths(ctx); err != nil {
		return err
	}
	if err := c.collectDatabaseLogCounters(ctx); err != nil {
		return err
	}

	return nil
}

// SQL Server's model_ databases are internal. Log counters have their own filter in SQL.
func isWorkloadDatabase(name string) bool { return name != "" && !strings.HasPrefix(name, "model_") }

func (c *Collector) collectDatabaseCounters(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryDatabaseCounters)
	if err != nil {
		return fmt.Errorf("database counters query failed: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var dbName, counterName string
		var value int64
		if err := rows.Scan(&dbName, &counterName, &value); err != nil {
			continue
		}

		dbName = strings.TrimSpace(dbName)
		counterName = strings.TrimSpace(counterName)

		if !isWorkloadDatabase(dbName) {
			continue
		}
		labels := c.metrics.databaseLabels(dbName)
		switch counterName {
		case "Active Transactions":
			c.metrics.databaseActiveTransactions.Observe(float64(value), labels)
		case "Transactions/sec":
			c.metrics.databaseTransactions.ObserveTotal(float64(value), labels)
		case "Write Transactions/sec":
			c.metrics.databaseWriteTransactions.ObserveTotal(float64(value), labels)
		case "Backup/Restore Throughput/sec":
			c.metrics.databaseBackupRestoreThroughput.ObserveTotal(float64(value), labels)
		case "Log Bytes Flushed/sec":
			c.metrics.databaseLogFlushed.ObserveTotal(float64(value), labels)
		case "Log Flushes/sec":
			c.metrics.databaseLogFlushes.ObserveTotal(float64(value), labels)
		}
	}

	return rows.Err()
}

type databaseLogCounters struct {
	sizeKB         int64
	usedKB         int64
	truncations    int64
	shrinks        int64
	hasSize        bool
	hasUsed        bool
	hasTruncations bool
	hasShrinks     bool
}

func (c *Collector) collectDatabaseLogCounters(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryDatabaseLogCounters)
	if err != nil {
		return fmt.Errorf("database log counters query failed: %w", err)
	}
	defer rows.Close()

	counters := make(map[string]*databaseLogCounters)

	for rows.Next() {
		var dbName, counterName string
		var value int64
		if err := rows.Scan(&dbName, &counterName, &value); err != nil {
			continue
		}
		if value < 0 {
			continue
		}

		dbName = strings.TrimSpace(dbName)
		counterName = strings.TrimSpace(counterName)
		if dbName == "" {
			continue
		}

		if counters[dbName] == nil {
			counters[dbName] = &databaseLogCounters{}
		}

		switch counterName {
		case "Log File(s) Size (KB)":
			counters[dbName].sizeKB = value
			counters[dbName].hasSize = true
		case "Log File(s) Used Size (KB)":
			counters[dbName].usedKB = value
			counters[dbName].hasUsed = true
		case "Log Truncations":
			counters[dbName].truncations = value
			counters[dbName].hasTruncations = true
		case "Log Shrinks":
			counters[dbName].shrinks = value
			counters[dbName].hasShrinks = true
		}
	}

	if err := rows.Err(); err != nil {
		return err
	}

	for dbName, values := range counters {
		labels := c.metrics.databaseLabels(dbName)

		if values.hasSize && values.hasUsed && values.sizeKB > 0 &&
			values.sizeKB <= maxKBToBytes && values.usedKB <= maxKBToBytes {
			usedBytes := values.usedKB * 1024
			freeKB := max(values.sizeKB-values.usedKB, 0)

			c.metrics.databaseLogSizeUsed.Observe(float64(usedBytes), labels)
			c.metrics.databaseLogSizeFree.Observe(float64(freeKB*1024), labels)

			if values.usedKB <= maxKBToCentiPercent {
				c.metrics.databaseLogPercentUsed.Observe(float64(values.usedKB*10000/values.sizeKB), labels)
			}
		}

		if values.hasTruncations {
			c.metrics.databaseLogTruncations.ObserveTotal(float64(values.truncations), labels)
		}
		if values.hasShrinks {
			c.metrics.databaseLogShrinks.ObserveTotal(float64(values.shrinks), labels)
		}
	}

	return nil
}

func (c *Collector) collectDatabaseSize(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryDatabaseSize)
	if err != nil {
		return fmt.Errorf("database size query failed: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var dbName string
		var size int64
		if err := rows.Scan(&dbName, &size); err != nil {
			continue
		}

		dbName = strings.TrimSpace(dbName)

		if !isWorkloadDatabase(dbName) {
			continue
		}
		labels := c.metrics.databaseLabels(dbName)
		c.metrics.databaseDataFileSize.Observe(float64(size), labels)
	}

	return rows.Err()
}

func (c *Collector) collectDatabaseStatus(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryDatabaseStatus)
	if err != nil {
		return fmt.Errorf("database status query failed: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var dbName string
		var state int64
		var isReadOnly bool
		if err := rows.Scan(&dbName, &state, &isReadOnly); err != nil {
			continue
		}

		dbName = strings.TrimSpace(dbName)

		if !isWorkloadDatabase(dbName) {
			continue
		}
		labels := c.metrics.databaseLabels(dbName)

		c.metrics.databaseState.ObserveStateSet(metrix.StateSetPoint{States: map[string]bool{
			"online":     state == 0,
			"restoring":  state == 1,
			"recovering": state == 2,
			"pending":    state == 3,
			"suspect":    state == 4,
			"emergency":  state == 5,
			"offline":    state == 6,
		}}, labels)

		c.metrics.databaseAccessMode.ObserveStateSet(metrix.StateSetPoint{States: map[string]bool{
			"read_only":  isReadOnly,
			"read_write": !isReadOnly,
		}}, labels)
	}

	return rows.Err()
}

func (c *Collector) collectIOStall(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryIOStall)
	if err != nil {
		return fmt.Errorf("IO stall query failed: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var dbName string
		var readMs, writeMs, totalMs int64
		if err := rows.Scan(&dbName, &readMs, &writeMs, &totalMs); err != nil {
			continue
		}

		dbName = strings.TrimSpace(dbName)
		if !isWorkloadDatabase(dbName) {
			continue
		}
		labels := c.metrics.databaseLabels(dbName)
		c.metrics.databaseIOStallRead.ObserveTotal(float64(readMs), labels)
		c.metrics.databaseIOStallWrite.ObserveTotal(float64(writeMs), labels)
	}

	return rows.Err()
}

func (c *Collector) collectLogGrowths(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryLogGrowths)
	if err != nil {
		return fmt.Errorf("log growths query failed: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var dbName string
		var growths int64
		if err := rows.Scan(&dbName, &growths); err != nil {
			continue
		}

		dbName = strings.TrimSpace(dbName)
		if !isWorkloadDatabase(dbName) {
			continue
		}
		labels := c.metrics.databaseLabels(dbName)
		c.metrics.databaseLogGrowths.ObserveTotal(float64(growths), labels)
	}

	return rows.Err()
}
