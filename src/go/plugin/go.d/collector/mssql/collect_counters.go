// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// Objects of the performance counters, without the server prefix. Some counters exist in more than one object:
// Buffer Node also has a Page life expectancy.
const (
	objectSQLStatistics = "SQL Statistics"
	objectSQLErrors     = "SQL Errors"
	objectBufferManager = "Buffer Manager"
	objectMemoryManager = "Memory Manager"
	objectAccessMethods = "Access Methods"
	objectDatabases     = "Databases"
	objectLocks         = "Locks"
)

const (
	counterBatchRequests = "Batch Requests/sec"
	counterSQLErrors     = "Errors/sec"
	counterPageSplits    = "Page Splits/sec"

	totalInstance = "_Total" // the sum of the other instances of a counter
)

// performanceCounter is one row of sys.dm_os_performance_counters.
type performanceCounter struct {
	name     string
	instance string // a database or a lock resource type, empty when the object has a single instance
	value    int64
}

// performanceCounters holds one reading of the view, by object.
type performanceCounters map[string][]performanceCounter

// readPerformanceCounters fails when a counter that every SQL Server has is missing. Other counters can be
// missing in old versions and leave a gap.
func (c *Collector) readPerformanceCounters(ctx context.Context) (performanceCounters, error) {
	counters := make(performanceCounters)
	err := c.queryRows(ctx, queryPerformanceCounters, "performance counters", func(rows *sql.Rows) error {
		var object string
		var pc performanceCounter
		if err := rows.Scan(&object, &pc.name, &pc.instance, &pc.value); err != nil {
			return err
		}
		// The prefix is "SQLServer:" for the default instance and "MSSQL$NAME:" for a named one.
		object = strings.TrimSpace(object[strings.LastIndexByte(object, ':')+1:])
		pc.name = strings.TrimSpace(pc.name)
		pc.instance = strings.TrimSpace(pc.instance)
		counters[object] = append(counters[object], pc)
		return nil
	})
	if err != nil {
		return nil, err
	}

	for _, required := range []struct{ object, name, instance string }{
		{objectSQLStatistics, counterBatchRequests, ""},
		{objectSQLErrors, counterSQLErrors, totalInstance},
		{objectAccessMethods, counterPageSplits, ""},
	} {
		if !slices.ContainsFunc(counters[required.object], func(pc performanceCounter) bool {
			return pc.name == required.name && pc.instance == required.instance
		}) {
			return nil, fmt.Errorf("performance counter '%s:%s' not found", required.object, required.name)
		}
	}
	return counters, nil
}

func (c *Collector) writeInstanceCounters(counters performanceCounters) {
	m := &c.metrics.instance
	for _, pc := range counters[objectSQLStatistics] {
		value := float64(pc.value)
		switch pc.name {
		case counterBatchRequests:
			m.batchRequests.ObserveTotal(value)
		case "SQL Compilations/sec":
			m.compilations.ObserveTotal(value)
		case "SQL Re-Compilations/sec":
			m.recompilations.ObserveTotal(value)
		case "Auto-Param Attempts/sec":
			m.autoParamAttempts.ObserveTotal(value)
		case "Safe Auto-Params/sec":
			m.autoParamSafe.ObserveTotal(value)
		case "Failed Auto-Params/sec":
			m.autoParamFailed.ObserveTotal(value)
		}
	}
	for _, pc := range counters[objectSQLErrors] {
		if pc.name == counterSQLErrors && pc.instance == totalInstance {
			m.sqlErrors.ObserveTotal(float64(pc.value))
		}
	}
	for _, pc := range counters[objectAccessMethods] {
		if pc.name == counterPageSplits {
			m.pageSplits.ObserveTotal(float64(pc.value))
		}
	}
	for _, pc := range counters[objectMemoryManager] {
		switch pc.name {
		case "Total Server Memory (KB)":
			m.memoryTotal.Observe(float64(pc.value * 1024))
		case "Connection Memory (KB)":
			m.memoryConnection.Observe(float64(pc.value * 1024))
		case "Memory Grants Pending":
			m.memoryPendingGrants.Observe(float64(pc.value))
		case "External benefit of memory":
			m.memoryExternalBenefit.Observe(float64(pc.value))
		}
	}
	c.writeBufferManager(counters[objectBufferManager])
}

func (c *Collector) writeBufferManager(counters []performanceCounter) {
	m := &c.metrics.instance
	var hits, hitsBase int64
	for _, pc := range counters {
		value := float64(pc.value)
		switch pc.name {
		case "Page reads/sec":
			m.bufferPageReads.ObserveTotal(value)
		case "Page writes/sec":
			m.bufferPageWrites.ObserveTotal(value)
		case "Buffer cache hit ratio":
			hits = pc.value
		case "Buffer cache hit ratio base":
			hitsBase = pc.value
		case "Checkpoint pages/sec":
			m.bufferCheckpointPages.ObserveTotal(value)
		case "Page life expectancy":
			m.bufferPageLifeExpectancy.Observe(value)
		case "Lazy writes/sec":
			m.bufferLazyWrites.ObserveTotal(value)
		case "Page lookups/sec":
			m.bufferPageLookups.ObserveTotal(value)
		}
	}

	// The ratio counter is only meaningful relative to its base counter.
	if hitsBase > 0 {
		m.bufferCacheHitRatio.Observe(float64(hits * 100 / hitsBase))
	}
}

func (c *Collector) writeDatabaseCounters(counters performanceCounters) {
	m := &c.metrics.database
	for _, pc := range counters[objectDatabases] {
		if pc.instance == totalInstance || pc.instance == "mssqlsystemresource" || !isWorkloadDatabase(pc.instance) {
			continue
		}
		labels := c.metrics.databaseLabels(pc.instance)
		value := float64(pc.value)
		switch pc.name {
		case "Active Transactions":
			m.activeTransactions.Observe(value, labels)
		case "Transactions/sec":
			m.transactions.ObserveTotal(value, labels)
		case "Write Transactions/sec":
			m.writeTransactions.ObserveTotal(value, labels)
		case "Backup/Restore Throughput/sec":
			m.backupRestoreThroughput.ObserveTotal(value, labels)
		case "Log Bytes Flushed/sec":
			m.logFlushed.ObserveTotal(value, labels)
		case "Log Flushes/sec":
			m.logFlushes.ObserveTotal(value, labels)
		case "Log Growths":
			m.logGrowths.ObserveTotal(value, labels)
		}
	}
}

// writeDatabaseLogCounters covers the user databases that collectDatabaseStatus found in the same cycle.
func (c *Collector) writeDatabaseLogCounters(counters performanceCounters) {
	m := &c.metrics.database
	sizeKB, usedKB := make(map[string]int64), make(map[string]int64)
	for _, pc := range counters[objectDatabases] {
		if !c.userDatabases[pc.instance] || pc.value < 0 {
			continue
		}
		switch pc.name {
		case "Log Truncations":
			m.logTruncations.ObserveTotal(float64(pc.value), c.metrics.databaseLabels(pc.instance))
		case "Log Shrinks":
			m.logShrinks.ObserveTotal(float64(pc.value), c.metrics.databaseLabels(pc.instance))
		case "Log File(s) Size (KB)":
			sizeKB[pc.instance] = pc.value
		case "Log File(s) Used Size (KB)":
			usedKB[pc.instance] = pc.value
		}
	}

	for database, used := range usedKB {
		size := sizeKB[database]
		if size == 0 {
			continue
		}
		labels := c.metrics.databaseLabels(database)
		m.logSizeUsed.Observe(float64(used)*1024, labels)
		m.logSizeFree.Observe(float64(max(size-used, 0))*1024, labels)
		m.logPercentUsed.Observe(float64(used*10000/size), labels) // hundredths of a percent
	}
}

// writeLockCounters writes the lock activity of each lock resource type.
func (c *Collector) writeLockCounters(counters performanceCounters) {
	m := &c.metrics.lock
	for _, pc := range counters[objectLocks] {
		if pc.instance == totalInstance {
			continue
		}
		labels := c.metrics.lockResourceLabels(pc.instance)
		value := float64(pc.value)
		switch pc.name {
		case "Number of Deadlocks/sec":
			m.deadlocks.ObserveTotal(value, labels)
		case "Lock Waits/sec":
			m.waits.ObserveTotal(value, labels)
		case "Lock Timeouts/sec":
			m.timeouts.ObserveTotal(value, labels)
		case "Lock Requests/sec":
			m.requests.ObserveTotal(value, labels)
		}
	}
}
