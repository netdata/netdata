// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// part is a share of the metrics that can be missing without the others.
type part struct {
	name string
	// has tells whether the server has this part. It is nil when every server has it.
	has func() bool
	// read collects the part and writes it only when the reading is complete.
	read func(context.Context) error
	// gap marks the values as missing after a failed read, or when the cycle ended before it. It is nil when the
	// charts get no update instead: metrix has no gaps for counters, states and most values with labels.
	gap func()
}

// newParts returns the parts in the order of the first cycle. Only the executions of jobs, replication, availability
// groups, backups and locks have queries that need a memory grant. They come last, because they wait when SQL Server is
// short of memory. Locks and backups can take the longest.
func (c *Collector) newParts() []part {
	m := &c.metrics.instance
	return []part{
		{name: "database status", read: c.collectDatabaseStatus},
		{name: "performance counters", read: c.collectPerformanceCounters, gap: gaps(
			m.bufferCacheHit, m.bufferPageLife, m.memory, m.memoryPending, m.memoryExternal)},
		{name: "database size", read: c.collectDatabaseSize},
		{name: "process memory", read: c.collectProcessMemory, gap: gaps(m.processMemory)},
		{name: "OS memory", read: c.collectOSMemory, gap: gaps(m.osMemory, m.osPagefile)},
		{name: "schedulers", read: c.collectSchedulers, gap: gaps(m.tasksWaiting, m.workers)},
		{name: "tempdb space", read: c.collectTempdb, gap: gaps(m.tempdbSpace)},
		{
			name: "session activity",
			read: c.collectSessionActivity,
			gap:  gaps(m.blocked, m.longestBlock, m.activeSessions),
		},
		{name: "oldest transaction", read: c.collectOldestTransaction, gap: gaps(m.oldestTransaction)},
		{name: "database IO", read: c.collectDatabaseIO},
		{name: "wait stats", read: c.collectWaits},
		{name: "SQL Server Agent jobs", read: c.collectJobs, gap: c.missJobs},
		{name: "replication", read: c.collectReplication},
		{name: "availability groups", has: c.hasAG, read: c.collectAvailabilityGroups},
		{name: "AG cluster", has: c.hasAG, read: c.optionalAG(c.collectAGCluster)},
		{name: "AG cluster members", has: c.hasAG, read: c.optionalAG(c.collectAGClusterMembers)},
		{name: "AG failover readiness", has: c.hasAG, read: c.optionalAG(c.collectAGFailoverReadiness)},
		{name: "AG page repair", has: c.hasAG, read: c.optionalAG(c.collectAGPageRepair)},
		{name: "AG threads", has: c.hasAGThreads, read: c.optionalAG(c.collectAGThreads)},
		{name: "backup history", has: c.hasBackupHistory, read: c.collectBackups, gap: c.missBackups},
		{name: "locks by resource", read: c.collectCurrentLocks, gap: c.missCurrentLocks},
	}
}

// collect fails only when the server cannot be reached or identified. A part that fails is missing in this cycle.
func (c *Collector) collect(ctx context.Context) error {
	c.cyclesSinceIO++
	if err := c.connectToServer(ctx); err != nil {
		return err
	}
	defer c.disconnect()
	return c.collectParts(ctx)
}

func (c *Collector) collectParts(ctx context.Context) error {
	for i, p := range c.parts {
		if !p.exists() {
			continue
		}
		err := p.read(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			p.miss()
		}
		// Some parts only write a debug message when one of their queries fails. A timeout costs the whole cycle time.
		if err = cmp.Or(err, c.conn.lost); err != nil {
			c.Limit("mssql:"+p.name, 1, time.Hour).Warningf("%v", err)
		}
		if c.conn.lost != nil {
			c.endCycleAt(i)
			return nil
		}
	}
	return nil
}

// connectToServer reads the sessions, which also tells the server apart from the one of the last cycle.
func (c *Collector) connectToServer(ctx context.Context) error {
	for retry := false; ; retry = true {
		if err := c.connect(ctx); err != nil {
			return err
		}
		err := c.collectSessions(ctx)
		if err == nil {
			return nil
		}
		c.disconnect()
		// The server can have closed the connection since the last cycle, for example in a restart.
		if retry || !errors.Is(err, errConnectionLost) {
			return err
		}
	}
}

// endCycleAt skips the parts after the one that lost the connection, and moves that one to the end. Otherwise it would
// keep the same parts from being read in every cycle.
func (c *Collector) endCycleAt(i int) {
	failed := c.parts[i]
	var names []string
	for _, p := range c.parts[i+1:] {
		if p.exists() {
			p.miss()
			names = append(names, p.name)
		}
	}
	if len(names) > 0 {
		c.Limit("mssql:partial", 1, time.Hour).Warningf(
			"partial collection: the cycle ended at %s, which timed out or lost the connection; not read: %s",
			failed.name, strings.Join(names, ", "))
	}
	c.parts = append(slices.Delete(c.parts, i, i+1), failed)
}

func (p part) exists() bool { return p.has == nil || p.has() }

func (p part) miss() {
	if p.gap != nil {
		p.gap()
	}
}

// checkRequiredViews fails detection when a required performance counter is missing or an instance-level view is not
// readable. Optional data, such as SQL Server Agent jobs, is not checked.
func (c *Collector) checkRequiredViews(ctx context.Context) error {
	if _, err := c.readPerformanceCounters(ctx); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()
	if _, err := c.conn.ExecContext(ctx, queryCheckInstanceViews); err != nil {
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
