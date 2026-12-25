// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
)

func (c *Collector) collectInstance(ctx context.Context) error {
	return runInOrder(ctx,
		c.collectSessions,
		c.collectBlockedProcesses,
		c.collectOldestTransaction,
		c.collectProcessMemory,
		c.collectOSMemory,
	)
}

func (c *Collector) collectSessions(ctx context.Context) error {
	var start time.Time
	var user, internal int64
	var version string
	var edition int
	if err := c.queryRow(ctx, querySessions, "sessions", &start, &user, &internal, &version, &edition); err != nil {
		return err
	}
	c.refreshServerInfo(version, edition)
	c.forgetOtherServer(start)

	m := &c.metrics.instance
	m.userConnections.Observe(float64(user))
	m.userSessions.Observe(float64(user))
	m.internalSessions.Observe(float64(internal))
	return nil
}

// forgetOtherServer resets I/O baselines and backup history after a restart or server change.
// Backup chart membership follows database names and can survive the change.
func (c *Collector) forgetOtherServer(start time.Time) {
	if start.Equal(c.serverStart) {
		return
	}
	c.serverStart = start
	c.databaseIO = nil
	c.backups = backupHistory{}
}

func (c *Collector) collectBlockedProcesses(ctx context.Context) error {
	var blocked, longestWaitMs int64
	err := c.queryRow(ctx, mssqlfunc.QueryBlockedSessions, "blocked processes", &blocked, &longestWaitMs)
	if err != nil {
		return err
	}

	m := &c.metrics.instance
	m.blockedProcesses.Observe(float64(blocked))
	// A wait can start after the server read its clock for this statement.
	m.longestBlockDuration.Observe(float64(max(0, longestWaitMs)) / 1000)
	return nil
}

func (c *Collector) collectOldestTransaction(ctx context.Context) error {
	var age int64
	err := c.queryRow(ctx, mssqlfunc.QueryOldestTransaction, "oldest transaction", &age)
	if err != nil {
		return err
	}

	// The start of a transaction is rounded and can be slightly ahead.
	c.metrics.instance.oldestTransactionAge.Observe(float64(max(0, age)))
	return nil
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
