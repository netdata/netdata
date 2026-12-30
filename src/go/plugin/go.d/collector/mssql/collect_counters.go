// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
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

	instanceUserErrors = "User Errors"
)

// Performance counters are identified by object, instance and counter name.
// Instance is empty for single-instance objects. Database names retain leading spaces.
type counterInstance struct {
	object string
	name   string
}

type counterGroup struct {
	counterInstance
	values counterValues
}

type counterValues map[string]int64

// gauge returns a missing value for a counter that the server does not have.
func (v counterValues) gauge(name string) float64 {
	if n, ok := v[name]; ok {
		return float64(n)
	}
	return math.NaN()
}

// readPerformanceCounters fails when a counter that every SQL Server has is missing. Other counters can be
// missing in old versions and leave a gap.
func (c *Collector) readPerformanceCounters(ctx context.Context) ([]counterGroup, error) {
	var groups []counterGroup
	byInstance := make(map[counterInstance]counterValues)
	var object, name, instance string
	var value int64
	err := c.queryRows(ctx, queryPerformanceCounters, "performance counters", func(rows *sql.Rows) error {
		if err := rows.Scan(&object, &name, &instance, &value); err != nil {
			return err
		}
		// The prefix is "SQLServer:" for the default instance and "MSSQL$NAME:" for a named one.
		object = strings.TrimSpace(object[strings.LastIndexByte(object, ':')+1:])
		key := counterInstance{object: object, name: instance}
		values := byInstance[key]
		if values == nil {
			// Keep the first-seen order when distinct SQL names render as the same chart label.
			values = make(counterValues)
			byInstance[key] = values
			groups = append(groups, counterGroup{counterInstance: key, values: values})
		}
		values[strings.TrimSpace(name)] = value
		return nil
	})
	if err != nil {
		return nil, err
	}

	for _, required := range []struct{ object, name, instance string }{
		{objectSQLStatistics, counterBatchRequests, ""},
		{objectSQLErrors, counterSQLErrors, instanceUserErrors},
		{objectAccessMethods, counterPageSplits, ""},
	} {
		key := counterInstance{object: required.object, name: required.instance}
		if _, ok := byInstance[key][required.name]; !ok {
			return nil, fmt.Errorf("performance counter '%s:%s' not found", required.object, required.name)
		}
	}
	return groups, nil
}

func (c *Collector) collectPerformanceCounters(ctx context.Context) error {
	groups, err := c.readPerformanceCounters(ctx)
	if err != nil {
		return err
	}
	for _, group := range groups {
		switch group.object {
		case objectDatabases:
			c.writeDatabaseCounters(group.name, group.values, c.userDatabases[group.name])
		case objectLocks:
			c.writeLockCounters(group.name, group.values)
		case objectSQLStatistics:
			c.writeSQLStatistics(group.values)
		case objectSQLErrors:
			c.writeSQLErrors(group.name, group.values)
		case objectAccessMethods:
			if group.name == "" {
				c.metrics.instance.pageSplits.ObserveTotal(float64(group.values[counterPageSplits]))
			}
		case objectMemoryManager:
			c.writeMemoryManager(group.values)
		case objectBufferManager:
			c.writeBufferManager(group.values)
		}
	}
	return nil
}

func (c *Collector) writeSQLStatistics(counters counterValues) {
	m := &c.metrics.instance
	for name, n := range counters {
		value := float64(n)
		switch name {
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
}

// writeSQLErrors writes one kind of errors, which SQL Server names in the instance of the counter.
func (c *Collector) writeSQLErrors(kind string, counters counterValues) {
	m := &c.metrics.instance
	value := float64(counters[counterSQLErrors])
	switch kind {
	case instanceUserErrors:
		m.userErrors.ObserveTotal(value)
	case "Info Errors":
		m.infoErrors.ObserveTotal(value)
	case "DB Offline Errors":
		m.databaseOfflineErrors.ObserveTotal(value)
	case "Kill Connection Errors":
		m.killConnectionErrors.ObserveTotal(value)
	}
}

func (c *Collector) writeMemoryManager(counters counterValues) {
	m := &c.metrics.instance
	m.memory.ObserveOptional(map[string]float64{
		"total":      counters.gauge("Total Server Memory (KB)") * 1024,
		"connection": counters.gauge("Connection Memory (KB)") * 1024,
	})
	m.memoryPending.ObserveOptional(map[string]float64{"grants": counters.gauge("Memory Grants Pending")})
	m.memoryExternal.ObserveOptional(map[string]float64{"benefit": counters.gauge("External benefit of memory")})
}

func (c *Collector) writeBufferManager(counters counterValues) {
	m := &c.metrics.instance
	for name, n := range counters {
		value := float64(n)
		switch name {
		case "Page reads/sec":
			m.bufferPageReads.ObserveTotal(value)
		case "Page writes/sec":
			m.bufferPageWrites.ObserveTotal(value)
		case "Checkpoint pages/sec":
			m.bufferCheckpointPages.ObserveTotal(value)
		case "Lazy writes/sec":
			m.bufferLazyWrites.ObserveTotal(value)
		case "Page lookups/sec":
			m.bufferPageLookups.ObserveTotal(value)
		}
	}

	m.bufferPageLife.ObserveOptional(map[string]float64{"expectancy": counters.gauge("Page life expectancy")})
	// The ratio counter is only meaningful relative to its base counter.
	ratio := math.NaN()
	if base := counters["Buffer cache hit ratio base"]; base > 0 {
		ratio = float64(counters["Buffer cache hit ratio"] * 100 / base)
	}
	m.bufferCacheHit.ObserveOptional(map[string]float64{"ratio": ratio})
}

func (c *Collector) writeDatabaseCounters(database string, values counterValues, user bool) {
	// Workload counters include system databases and can precede catalog visibility
	// during CREATE DATABASE. Log usage and maintenance need a visible user database.
	workload := isWorkloadDatabase(database)
	if !workload && !user {
		return
	}
	labels := c.metrics.databaseLabels(database)
	if workload {
		c.writeWorkloadCounters(values, labels)
	}
	if user {
		c.writeDatabaseLogCounters(values, labels)
	}
}

func (c *Collector) writeWorkloadCounters(counters counterValues, labels metrix.LabelSet) {
	m := &c.metrics.database
	for name, n := range counters {
		value := float64(n)
		switch name {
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

func (c *Collector) writeDatabaseLogCounters(counters counterValues, labels metrix.LabelSet) {
	m := &c.metrics.database
	if n, ok := counters["Log Truncations"]; ok && n >= 0 {
		m.logTruncations.ObserveTotal(float64(n), labels)
	}
	if n, ok := counters["Log Shrinks"]; ok && n >= 0 {
		m.logShrinks.ObserveTotal(float64(n), labels)
	}

	size := counters["Log File(s) Size (KB)"]
	used, ok := counters["Log File(s) Used Size (KB)"]
	if size <= 0 || !ok || used < 0 {
		return
	}
	m.logSizeUsed.Observe(float64(used)*1024, labels)
	m.logSizeFree.Observe(float64(max(size-used, 0))*1024, labels)
	m.logPercentUsed.Observe(float64(used*10000/size), labels) // hundredths of a percent
}

// writeLockCounters writes the lock activity of each lock resource type.
func (c *Collector) writeLockCounters(resource string, values counterValues) {
	m := &c.metrics.lock
	labels := c.metrics.lockResourceLabels(resource)
	for name, n := range values {
		value := float64(n)
		switch name {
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
