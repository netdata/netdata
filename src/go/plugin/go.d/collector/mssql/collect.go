// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"fmt"
)

// collect reads every metric area. A failure in the performance counters or in the instance, database
// or wait views fails the cycle. Jobs, replication and availability groups need their own grants and may
// not exist on the instance. Load, tempdb, backup history and current locks are also optional.
// After a successful reading, failures in these queries can produce empty chart updates.
func (c *Collector) collect(ctx context.Context) error {
	if err := c.ensureConnection(ctx); err != nil {
		return err
	}
	if err := c.detectAvailabilityGroups(ctx); err != nil {
		return err
	}

	if err := c.collectInstance(ctx); err != nil {
		return err
	}
	counters, err := c.readPerformanceCounters(ctx)
	if err != nil {
		return err
	}
	if err := c.collectDatabaseSize(ctx); err != nil {
		return err
	}
	userDatabases, err := c.collectDatabaseStatus(ctx)
	if err != nil {
		return err
	}
	io, err := c.readDatabaseIO(ctx)
	if err != nil {
		return err
	}
	if err := c.collectWaits(ctx); err != nil {
		return err
	}
	c.writePerformanceCounters(counters, userDatabases)
	c.collectLoad(ctx)
	c.collectTempdb(ctx)
	c.collectBackups(ctx)
	jobs := c.collectJobs(ctx)
	c.collectReplication(ctx)
	if c.hadrEnabled {
		c.collectAvailabilityGroups(ctx)
	}
	c.collectCurrentLocks(ctx) // last, because it can take the longest

	// Advance baselines and inventory only for the snapshot that will be published.
	if err := ctx.Err(); err != nil {
		return err
	}
	c.writeDatabaseIO(io)
	c.databaseIO = io
	c.agentJobs = jobs
	return nil
}

// checkRequiredViews fails detection when a later collection would fail: a required performance
// counter is missing, or an instance-level view is not readable.
// Optional data, such as SQL Server Agent jobs, is not checked.
func (c *Collector) checkRequiredViews(ctx context.Context) error {
	if _, err := c.readPerformanceCounters(ctx); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()
	if _, err := c.db.ExecContext(ctx, queryCheckInstanceViews); err != nil {
		return fmt.Errorf("instance views check failed: %w", err)
	}
	return nil
}

// runInOrder stops at the first step that fails.
func runInOrder(ctx context.Context, steps ...func(context.Context) error) error {
	for _, step := range steps {
		if err := step(ctx); err != nil {
			return err
		}
	}
	return nil
}
