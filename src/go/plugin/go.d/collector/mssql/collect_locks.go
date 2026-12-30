// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"cmp"
	"context"
	"database/sql"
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

// collectCurrentLocks counts the locks that are granted or waited for right now.
func (c *Collector) collectCurrentLocks(ctx context.Context) error {
	if time.Now().Before(c.currentLocksRetryAt) {
		c.missCurrentLocks()
		return nil
	}

	limit := min(currentLocksTimeout, c.Timeout.Duration())
	queryCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	started := time.Now()
	counts, err := c.readCurrentLocks(queryCtx)
	if err != nil {
		// Measure the time. The error does not name the deadline when the server is slow to cancel the query, and the
		// deadline of the query itself can pass before that of queryCtx.
		if time.Since(started) < limit {
			return err
		}
		c.currentLocksRetryAt = time.Now().Add(currentLocksRetryDelay)
		return fmt.Errorf(
			"counting the current locks took longer than %s, next attempt in %s",
			limit,
			currentLocksRetryDelay,
		)
	}

	current := c.metrics.lock.current
	for resource, count := range counts {
		current.Add(resource, map[string]float64{"count": count}, metrix.Label{Key: "resource", Value: resource})
	}
	// Send one blank before retirement so silence cannot bridge a later failed poll.
	current.EndPoll(2)
	return nil
}

func (c *Collector) missCurrentLocks() { c.metrics.lock.current.EndListing(false) }

// Unlike the other parts, this one needs every row: a part of the groups would look like fewer locks.
func (c *Collector) readCurrentLocks(ctx context.Context) (map[string]float64, error) {
	counts := make(map[string]float64)
	var scanErr error
	err := c.queryRows(ctx, queryLocksByResource, "locks by resource", func(rows *sql.Rows) error {
		var resource string
		var count int64
		if err := rows.Scan(&resource, &count); err != nil {
			scanErr = fmt.Errorf("locks by resource query failed: %w", err)
			return err
		}
		counts[strings.TrimSpace(resource)] = float64(count)
		return nil
	})
	return counts, cmp.Or(err, scanErr)
}
