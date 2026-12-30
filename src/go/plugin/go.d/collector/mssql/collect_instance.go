// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
)

func (c *Collector) collectSessions(ctx context.Context) error {
	var start time.Time
	var user, internal int64
	var version string
	var edition int
	var hadr sql.NullBool // NULL on editions without Always On
	err := c.queryRow(ctx, querySessions, "sessions", &start, &user, &internal, &version, &edition, &hadr)
	if err != nil {
		return err
	}
	c.hadrEnabled = hadr.Bool
	c.refreshServerInfo(version, edition)
	c.forgetOtherServer(start)

	m := &c.metrics.instance
	m.userConnections.Observe(float64(user))
	m.userSessions.Observe(float64(user))
	m.internalSessions.Observe(float64(internal))
	return nil
}

// forgetOtherServer resets I/O baselines, backup history and databases after a restart or server change.
// Backup chart membership follows database names and can survive the change.
func (c *Collector) forgetOtherServer(start time.Time) {
	if start.Equal(c.serverStart) {
		return
	}
	c.serverStart = start
	c.databaseIO = nil
	c.backups = backupHistory{}
	c.userDatabases, c.onlineDatabases = nil, nil
}

func (c *Collector) collectBlockedProcesses(ctx context.Context) error {
	var blocked, longestWaitMs int64
	err := c.queryRow(ctx, mssqlfunc.QueryBlockedSessions, "blocked processes", &blocked, &longestWaitMs)
	if err != nil {
		return err
	}

	m := &c.metrics.instance
	m.blocked.ObserveOptional(map[string]float64{"processes": float64(blocked)})
	// A wait can start after the server read its clock for this statement.
	m.longestBlock.ObserveOptional(map[string]float64{"duration": float64(max(0, longestWaitMs)) / 1000})
	return nil
}

func (c *Collector) collectOldestTransaction(ctx context.Context) error {
	var age int64
	err := c.queryRow(ctx, mssqlfunc.QueryOldestTransaction, "oldest transaction", &age)
	if err != nil {
		return err
	}

	// The start of a transaction is rounded and can be slightly ahead.
	c.metrics.instance.oldestTransaction.ObserveOptional(map[string]float64{"age": float64(max(0, age))})
	return nil
}

func (c *Collector) collectProcessMemory(ctx context.Context) error {
	var resident, virtual, utilization, pageFaults int64
	err := c.queryRow(ctx, queryProcessMemory, "process memory", &resident, &virtual, &utilization, &pageFaults)
	if err != nil {
		return err
	}

	m := &c.metrics.instance
	m.processMemory.ObserveOptional(map[string]float64{
		"resident": float64(resident), "virtual": float64(virtual), "utilization": float64(utilization),
	})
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
	m.osMemory.ObserveOptional(map[string]float64{"used": float64(used), "available": float64(available)})
	m.osPagefile.ObserveOptional(map[string]float64{
		"used": float64(pagefileUsed), "available": float64(pagefileAvailable),
	})
	return nil
}
