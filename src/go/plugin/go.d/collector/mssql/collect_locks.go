// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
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
	current := c.metrics.lock.current
	if time.Now().Before(c.currentLocksRetryAt) {
		current.EndListing(false)
		return
	}

	limit := min(currentLocksTimeout, c.Timeout.Duration())
	queryCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	counts, err := c.readCurrentLocks(queryCtx)
	if err == nil {
		for resource, count := range counts {
			current.Add(resource, map[string]float64{"count": count}, metrix.Label{Key: "resource", Value: resource})
		}
		// Send one blank before retirement so silence cannot bridge a later failed poll.
		current.EndPoll(2)
		return
	}
	current.EndListing(false)
	if ctx.Err() != nil {
		return
	}
	if queryCtx.Err() != nil { // the error does not name the deadline when the server is slow to cancel the query
		c.currentLocksRetryAt = time.Now().Add(currentLocksRetryDelay)
		err = fmt.Errorf("counting the current locks took longer than %s, next attempt in %s", limit, currentLocksRetryDelay)
	} else {
		err = fmt.Errorf("locks by resource query failed: %w", err)
	}
	c.Limit("mssql:locks", 1, time.Hour).Warningf("%v", err)
}

// Unlike queryRows, this read must succeed for every group. Even a partial listing
// would publish counts for known resources if we added them before the last row.
func (c *Collector) readCurrentLocks(ctx context.Context) (map[string]float64, error) {
	rows, err := c.db.QueryContext(ctx, queryLocksByResource)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	counts := make(map[string]float64)
	for rows.Next() {
		var resource string
		var count int64
		if err := rows.Scan(&resource, &count); err != nil {
			return nil, err
		}
		counts[strings.TrimSpace(resource)] = float64(count)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return counts, nil
}
