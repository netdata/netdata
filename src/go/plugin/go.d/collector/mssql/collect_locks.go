// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

const (
	// SQL Server needs about 2.5 seconds of CPU time to list a million locks. The limit keeps the query from
	// becoming a load of its own and from delaying the metrics, and the pause keeps it from trying in every cycle.
	currentLocksTimeout    = time.Second
	currentLocksRetryDelay = time.Minute
)

// collectCurrentLocks counts the locks that are granted or waited for right now. The chart has a gap while they
// cannot be counted.
func (c *Collector) collectCurrentLocks(ctx context.Context) {
	if time.Now().Before(c.currentLocksRetryAt) {
		return
	}

	limit := min(currentLocksTimeout, c.Timeout.Duration())
	queryCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	err := c.queryRows(queryCtx, queryLocksByResource, "locks by resource", func(rows *sql.Rows) error {
		var resource string
		var count int64
		if err := rows.Scan(&resource, &count); err != nil {
			return err
		}
		c.metrics.lock.current.Observe(float64(count), c.metrics.lockResourceLabels(resource))
		return nil
	})
	if err == nil || ctx.Err() != nil {
		return
	}
	if queryCtx.Err() != nil { // the error does not name the deadline when the server is slow to cancel the query
		c.currentLocksRetryAt = time.Now().Add(currentLocksRetryDelay)
		err = fmt.Errorf("counting the current locks took longer than %s, next attempt in %s", limit, currentLocksRetryDelay)
	}
	c.Limit("mssql:locks", 1, time.Hour).Warningf("%v", err)
}
