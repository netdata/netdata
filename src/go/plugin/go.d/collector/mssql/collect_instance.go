// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) collectInstance(ctx context.Context) error {
	return runInOrder(ctx,
		c.collectSessions,
		c.collectBlockedProcesses,
		c.collectBatchRequests,
		c.collectCompilations,
		c.collectSQLErrors,
		c.collectBufferManager,
		c.collectMemoryManager,
		c.collectPageSplits,
		c.collectProcessMemory,
		c.collectOSMemory,
		c.collectSchedulers,
	)
}

func (c *Collector) collectSessions(ctx context.Context) error {
	var user, internal int64
	if err := c.queryRow(ctx, querySessions, "sessions", &user, &internal); err != nil {
		return err
	}

	m := &c.metrics.instance
	m.userConnections.Observe(float64(user))
	m.userSessions.Observe(float64(user))
	m.internalSessions.Observe(float64(internal))
	return nil
}

func (c *Collector) collectBlockedProcesses(ctx context.Context) error {
	var blocked int64
	if err := c.queryRow(ctx, queryBlockedProcesses, "blocked processes", &blocked); err != nil {
		return err
	}

	c.metrics.instance.blockedProcesses.Observe(float64(blocked))
	return nil
}

func (c *Collector) collectBatchRequests(ctx context.Context) error {
	return c.collectCounter(ctx, queryBatchRequests, "batch requests", c.metrics.instance.batchRequests)
}

func (c *Collector) collectSQLErrors(ctx context.Context) error {
	return c.collectCounter(ctx, querySQLErrors, "sql errors", c.metrics.instance.sqlErrors)
}

func (c *Collector) collectPageSplits(ctx context.Context) error {
	return c.collectCounter(ctx, queryPageSplits, "page splits", c.metrics.instance.pageSplits)
}

func (c *Collector) collectCounter(ctx context.Context, query, name string, metric metrix.SnapshotCounter) error {
	value, err := c.queryCounter(ctx, query, name)
	if err != nil {
		return err
	}

	metric.ObserveTotal(float64(value))
	return nil
}

func (c *Collector) collectCompilations(ctx context.Context) error {
	m := &c.metrics.instance
	return c.queryCounters(ctx, queryCompilations, "compilations", func(counter string, value int64) {
		switch counter {
		case "SQL Compilations/sec":
			m.compilations.ObserveTotal(float64(value))
		case "SQL Re-Compilations/sec":
			m.recompilations.ObserveTotal(float64(value))
		case "Auto-Param Attempts/sec":
			m.autoParamAttempts.ObserveTotal(float64(value))
		case "Safe Auto-Params/sec":
			m.autoParamSafe.ObserveTotal(float64(value))
		case "Failed Auto-Params/sec":
			m.autoParamFailed.ObserveTotal(float64(value))
		}
	})
}

func (c *Collector) collectBufferManager(ctx context.Context) error {
	m := &c.metrics.instance
	var hits, hitsBase int64
	err := c.queryCounters(ctx, queryBufferManager, "buffer manager", func(counter string, value int64) {
		switch counter {
		case "Page reads/sec":
			m.bufferPageReads.ObserveTotal(float64(value))
		case "Page writes/sec":
			m.bufferPageWrites.ObserveTotal(float64(value))
		case "Buffer cache hit ratio":
			hits = value
		case "Buffer cache hit ratio base":
			hitsBase = value
		case "Checkpoint pages/sec":
			m.bufferCheckpointPages.ObserveTotal(float64(value))
		case "Page life expectancy":
			m.bufferPageLifeExpectancy.Observe(float64(value))
		case "Lazy writes/sec":
			m.bufferLazyWrites.ObserveTotal(float64(value))
		case "Page lookups/sec":
			m.bufferPageLookups.ObserveTotal(float64(value))
		}
	})
	if err != nil {
		return err
	}

	// The ratio counter is only meaningful relative to its base counter.
	if hitsBase > 0 {
		m.bufferCacheHitRatio.Observe(float64(hits * 100 / hitsBase))
	}
	return nil
}

func (c *Collector) collectMemoryManager(ctx context.Context) error {
	m := &c.metrics.instance
	return c.queryCounters(ctx, queryMemoryManager, "memory manager", func(counter string, value int64) {
		switch counter {
		case "Total Server Memory (KB)":
			m.memoryTotal.Observe(float64(value * 1024))
		case "Connection Memory (KB)":
			m.memoryConnection.Observe(float64(value * 1024))
		case "Memory Grants Pending":
			m.memoryPendingGrants.Observe(float64(value))
		case "External benefit of memory":
			m.memoryExternalBenefit.Observe(float64(value))
		}
	})
}

func (c *Collector) collectProcessMemory(ctx context.Context) error {
	var resident, virtual, utilization, pageFaults int64
	err := c.queryRow(ctx, queryProcessMemory, "process memory", &resident, &virtual, &utilization, &pageFaults)
	if err != nil {
		return err
	}

	m := &c.metrics.instance
	m.processMemoryResident.Observe(float64(resident))
	m.processMemoryVirtual.Observe(float64(virtual))
	m.processMemoryUtilization.Observe(float64(utilization))
	m.processPageFaults.ObserveTotal(float64(pageFaults))
	return nil
}

func (c *Collector) collectOSMemory(ctx context.Context) error {
	var used, available, pagefileUsed, pagefileAvailable int64
	err := c.queryRow(ctx, queryOSMemory, "OS memory", &used, &available, &pagefileUsed, &pagefileAvailable)
	if err != nil {
		return err
	}

	m := &c.metrics.instance
	m.osMemoryUsed.Observe(float64(used))
	m.osMemoryAvailable.Observe(float64(available))
	m.osPagefileUsed.Observe(float64(pagefileUsed))
	m.osPagefileAvailable.Observe(float64(pagefileAvailable))
	return nil
}

func (c *Collector) collectSchedulers(ctx context.Context) error {
	var online, runnable, runnableMax, workQueue, activeWorkers, currentWorkers int64
	err := c.queryRow(ctx, querySchedulers, "schedulers",
		&online, &runnable, &runnableMax, &workQueue, &activeWorkers, &currentWorkers)
	if err != nil {
		return err
	}

	m := &c.metrics.instance
	m.schedulersOnline.Observe(float64(online))
	m.schedulerRunnableTasks.Observe(float64(runnable))
	m.schedulerRunnableMax.Observe(float64(runnableMax))
	m.schedulerWorkQueue.Observe(float64(workQueue))
	m.schedulerActiveWorkers.Observe(float64(activeWorkers))
	m.schedulerCurrentWorkers.Observe(float64(currentWorkers))
	return nil
}
