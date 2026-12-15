// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) collectLockStatsByResourceType(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryDatabaseLocks)
	if err != nil {
		return fmt.Errorf("lock stats query failed: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var resourceType, counterName string
		var value int64
		if err := rows.Scan(&resourceType, &counterName, &value); err != nil {
			continue
		}

		resourceType = strings.TrimSpace(resourceType)
		counterName = strings.TrimSpace(counterName)

		// The Locks counter reports the resource type in instance_name.
		labels := c.metrics.meter.LabelSet(metrix.Label{Key: "resource", Value: resourceType})
		switch counterName {
		case "Number of Deadlocks/sec":
			c.metrics.lockStatsDeadlocks.ObserveTotal(float64(value), labels)
		case "Lock Waits/sec":
			c.metrics.lockStatsWaits.ObserveTotal(float64(value), labels)
		case "Lock Timeouts/sec":
			c.metrics.lockStatsTimeouts.ObserveTotal(float64(value), labels)
		case "Lock Requests/sec":
			c.metrics.lockStatsRequests.ObserveTotal(float64(value), labels)
		}
	}

	return rows.Err()
}

func (c *Collector) collectLockMetrics(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryLocksByResource)
	if err != nil {
		return fmt.Errorf("locks by resource query failed: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var resourceType string
		var count int64
		if err := rows.Scan(&resourceType, &count); err != nil {
			continue
		}

		resourceType = strings.TrimSpace(resourceType)

		labels := c.metrics.meter.LabelSet(metrix.Label{Key: "resource", Value: resourceType})
		c.metrics.locksCount.Observe(float64(count), labels)
	}

	return rows.Err()
}

func (c *Collector) collectWaitStats(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryWaitStats)
	if err != nil {
		return fmt.Errorf("wait stats query failed: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var waitType string
		var totalWait, resourceWait, signalWait, maxWait, waitingTasks int64
		if err := rows.Scan(&waitType, &totalWait, &resourceWait, &signalWait, &maxWait, &waitingTasks); err != nil {
			continue
		}

		waitType = strings.TrimSpace(waitType)
		waitCategory := getWaitCategory(waitType)

		labels := c.metrics.meter.LabelSet(
			metrix.Label{Key: "wait_type", Value: waitType},
			metrix.Label{Key: "wait_category", Value: waitCategory},
		)
		c.metrics.waitTotalMS.ObserveTotal(float64(totalWait), labels)
		c.metrics.waitResourceMS.ObserveTotal(float64(resourceWait), labels)
		c.metrics.waitSignalMS.ObserveTotal(float64(signalWait), labels)
		c.metrics.waitMaxMS.Observe(float64(maxWait), labels)
		c.metrics.waitTasks.ObserveTotal(float64(waitingTasks), labels)
	}

	return rows.Err()
}
