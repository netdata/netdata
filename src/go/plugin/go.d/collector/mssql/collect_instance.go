// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"fmt"
	"strings"
)

func (c *Collector) collectInstanceMetrics(ctx context.Context) error {
	if err := c.collectUserConnections(ctx); err != nil {
		return err
	}
	if err := c.collectBlockedProcesses(ctx); err != nil {
		return err
	}
	requests, err := c.batchRequests(ctx)
	if err != nil {
		return err
	}
	c.metrics.batchRequests.ObserveTotal(float64(requests))
	if err := c.collectCompilations(ctx); err != nil {
		return err
	}
	if err := c.collectSQLErrors(ctx); err != nil {
		return err
	}
	if err := c.collectBufferManager(ctx); err != nil {
		return err
	}
	if err := c.collectMemoryManager(ctx); err != nil {
		return err
	}
	if err := c.collectAccessMethods(ctx); err != nil {
		return err
	}
	// Process and OS memory metrics (always collected)
	if err := c.collectProcessMemory(ctx); err != nil {
		return err
	}
	if err := c.collectOSMemory(ctx); err != nil {
		return err
	}

	return nil
}

func (c *Collector) collectUserConnections(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	var userConns, sysConns int64
	err := c.db.QueryRowContext(ctx, queryUserConnections).Scan(&userConns, &sysConns)
	if err != nil {
		return fmt.Errorf("user connections query failed: %w", err)
	}

	c.metrics.userConnections.Observe(float64(userConns))
	// Session connections: user vs internal (system)
	c.metrics.sessionConnectionsUser.Observe(float64(userConns))
	c.metrics.sessionConnectionsInternal.Observe(float64(sysConns))

	return nil
}

func (c *Collector) collectBlockedProcesses(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	var blocked int64
	err := c.db.QueryRowContext(ctx, queryBlockedProcesses).Scan(&blocked)
	if err != nil {
		return fmt.Errorf("blocked processes query failed: %w", err)
	}

	c.metrics.blockedProcesses.Observe(float64(blocked))

	return nil
}

func (c *Collector) batchRequests(ctx context.Context) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	var value int64
	err := c.db.QueryRowContext(ctx, queryBatchRequests).Scan(&value)
	if err != nil {
		return 0, fmt.Errorf("batch requests query failed: %w", err)
	}

	return value, nil
}

func (c *Collector) collectCompilations(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryCompilations)
	if err != nil {
		return fmt.Errorf("compilations query failed: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var counterName string
		var value int64
		if err := rows.Scan(&counterName, &value); err != nil {
			continue
		}

		counterName = strings.TrimSpace(counterName)
		switch counterName {
		case "SQL Compilations/sec":
			c.metrics.sqlCompilations.ObserveTotal(float64(value))
		case "SQL Re-Compilations/sec":
			c.metrics.sqlRecompilations.ObserveTotal(float64(value))
		case "Auto-Param Attempts/sec":
			c.metrics.autoParamAttempts.ObserveTotal(float64(value))
		case "Safe Auto-Params/sec":
			c.metrics.autoParamSafe.ObserveTotal(float64(value))
		case "Failed Auto-Params/sec":
			c.metrics.autoParamFailed.ObserveTotal(float64(value))
		}
	}

	return rows.Err()
}

func (c *Collector) collectBufferManager(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryBufferManager)
	if err != nil {
		return fmt.Errorf("buffer manager query failed: %w", err)
	}
	defer rows.Close()

	var cacheHitRatio, cacheHitRatioBase int64

	for rows.Next() {
		var counterName string
		var value int64
		if err := rows.Scan(&counterName, &value); err != nil {
			continue
		}

		counterName = strings.TrimSpace(counterName)
		switch counterName {
		case "Page reads/sec":
			c.metrics.bufferPageReads.ObserveTotal(float64(value))
		case "Page writes/sec":
			c.metrics.bufferPageWrites.ObserveTotal(float64(value))
		case "Buffer cache hit ratio":
			cacheHitRatio = value
		case "Buffer cache hit ratio base":
			cacheHitRatioBase = value
		case "Checkpoint pages/sec":
			c.metrics.bufferCheckpointPages.ObserveTotal(float64(value))
		case "Page life expectancy":
			c.metrics.bufferPageLifeExpectancy.Observe(float64(value))
		case "Lazy writes/sec":
			c.metrics.bufferLazyWrites.ObserveTotal(float64(value))
		case "Page lookups/sec":
			c.metrics.bufferPageLookups.ObserveTotal(float64(value))
		}
	}

	// Calculate hit ratio as percentage
	if cacheHitRatioBase > 0 {
		c.metrics.bufferCacheHitRatio.Observe(float64((cacheHitRatio * 100) / cacheHitRatioBase))
	}

	return rows.Err()
}

func (c *Collector) collectMemoryManager(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryMemoryManager)
	if err != nil {
		return fmt.Errorf("memory manager query failed: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var counterName string
		var value int64
		if err := rows.Scan(&counterName, &value); err != nil {
			continue
		}

		counterName = strings.TrimSpace(counterName)
		switch counterName {
		case "Total Server Memory (KB)":
			c.metrics.memoryTotal.Observe(float64(value * 1024))
		case "Connection Memory (KB)":
			c.metrics.memoryConnection.Observe(float64(value * 1024))
		case "Memory Grants Pending":
			c.metrics.memoryPendingGrants.Observe(float64(value))
		case "External benefit of memory":
			c.metrics.memoryExternalBenefit.Observe(float64(value))
		}
	}

	return rows.Err()
}

func (c *Collector) collectAccessMethods(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	var value int64
	err := c.db.QueryRowContext(ctx, queryAccessMethods).Scan(&value)
	if err != nil {
		return fmt.Errorf("access methods query failed: %w", err)
	}

	c.metrics.pageSplits.ObserveTotal(float64(value))

	return nil
}

func (c *Collector) collectSQLErrors(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	var value int64
	err := c.db.QueryRowContext(ctx, querySQLErrors).Scan(&value)
	if err != nil {
		return fmt.Errorf("sql errors query failed: %w", err)
	}

	c.metrics.sqlErrorsTotal.ObserveTotal(float64(value))

	return nil
}

func (c *Collector) collectProcessMemory(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	var resident, virtual, utilization, pageFaults int64
	err := c.db.QueryRowContext(ctx, queryProcessMemory).Scan(&resident, &virtual, &utilization, &pageFaults)
	if err != nil {
		return fmt.Errorf("process memory query failed: %w", err)
	}

	c.metrics.processMemoryResident.Observe(float64(resident))
	c.metrics.processMemoryVirtual.Observe(float64(virtual))
	c.metrics.processMemoryUtilization.Observe(float64(utilization))
	c.metrics.processPageFaults.ObserveTotal(float64(pageFaults))

	return nil
}

func (c *Collector) collectOSMemory(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	var memUsed, memAvailable, pagefileUsed, pagefileAvailable int64
	err := c.db.QueryRowContext(ctx, queryOSMemory).Scan(&memUsed, &memAvailable, &pagefileUsed, &pagefileAvailable)
	if err != nil {
		return fmt.Errorf("OS memory query failed: %w", err)
	}

	c.metrics.osMemoryUsed.Observe(float64(memUsed))
	c.metrics.osMemoryAvailable.Observe(float64(memAvailable))
	c.metrics.osPagefileUsed.Observe(float64(pagefileUsed))
	c.metrics.osPagefileAvailable.Observe(float64(pagefileAvailable))

	return nil
}
