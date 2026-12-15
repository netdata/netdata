// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
)

func (c *Collector) collectLocks(ctx context.Context) error {
	return runInOrder(ctx, c.collectLockStats, c.collectCurrentLocks)
}

// collectLockStats reads the lock activity counters of each lock resource type.
func (c *Collector) collectLockStats(ctx context.Context) error {
	m := &c.metrics.lock
	return c.queryInstanceCounters(ctx, queryLockStats, "lock stats",
		func(resource, counter string, value int64) {
			labels := c.metrics.lockResourceLabels(resource)
			switch counter {
			case "Number of Deadlocks/sec":
				m.deadlocks.ObserveTotal(float64(value), labels)
			case "Lock Waits/sec":
				m.waits.ObserveTotal(float64(value), labels)
			case "Lock Timeouts/sec":
				m.timeouts.ObserveTotal(float64(value), labels)
			case "Lock Requests/sec":
				m.requests.ObserveTotal(float64(value), labels)
			}
		})
}

// collectCurrentLocks counts the locks that are granted or waited for right now.
func (c *Collector) collectCurrentLocks(ctx context.Context) error {
	return c.queryRows(ctx, queryLocksByResource, "locks by resource", func(rows *sql.Rows) error {
		var resource string
		var count int64
		if err := rows.Scan(&resource, &count); err != nil {
			return err
		}
		c.metrics.lock.current.Observe(float64(count), c.metrics.lockResourceLabels(resource))
		return nil
	})
}
