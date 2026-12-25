// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
)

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
