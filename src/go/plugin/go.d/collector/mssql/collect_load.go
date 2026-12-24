// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"math"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/waitcategory"
)

// activity is what an active session does: it uses the CPU, or it waits for something.
type activity int

// When the workers of a parallel query do different things, the first one in this order counts.
// Waiting for other workers comes last, because it does not say what the query waits for.
const (
	activityCPU activity = iota // also a session that is ready and waits for a CPU
	activityLock
	activityBufferIO
	activityTransactionLogIO
	activityOtherDiskIO
	activityNetworkIO
	activityLatch
	activityBufferLatch
	activityMemory
	activityPreemptive
	activityReplication
	activityOther
	activityParallelism
	activityNone // idle
)

// activityNames are the dimensions of the chart.
var activityNames = [activityNone]string{
	activityCPU:              "cpu",
	activityLock:             "lock",
	activityBufferIO:         "buffer_io",
	activityTransactionLogIO: "tran_log_io",
	activityOtherDiskIO:      "other_disk_io",
	activityNetworkIO:        "network_io",
	activityLatch:            "latch",
	activityBufferLatch:      "buffer_latch",
	activityMemory:           "memory",
	activityPreemptive:       "preemptive",
	activityReplication:      "replication",
	activityOther:            "other",
	activityParallelism:      "parallelism",
}

// activityByCategory leaves out the rare wait categories, which count as other. A query that waits for
// a worker thread has no request yet, so it is not an active session: see querySchedulers.
var activityByCategory = map[string]activity{
	waitcategory.CPU:              activityCPU,
	waitcategory.Lock:             activityLock,
	waitcategory.BufferIO:         activityBufferIO,
	waitcategory.TransactionLogIO: activityTransactionLogIO,
	waitcategory.OtherDiskIO:      activityOtherDiskIO,
	waitcategory.NetworkIO:        activityNetworkIO,
	waitcategory.Latch:            activityLatch,
	waitcategory.BufferLatch:      activityBufferLatch,
	waitcategory.Memory:           activityMemory,
	waitcategory.Preemptive:       activityPreemptive,
	waitcategory.Replication:      activityReplication,
	waitcategory.Parallelism:      activityParallelism,
}

// activityOf returns the activity of a task. The wait type is empty when the task does not wait.
func activityOf(waitType string) activity {
	if waitType == "" {
		return activityCPU
	}
	if waitcategory.IsIdle(waitType) {
		return activityNone
	}
	if a, ok := activityByCategory[waitcategory.Of(waitType)]; ok {
		return a
	}
	return activityOther
}

// collectLoad reads what the server does at this moment. A read that fails leaves a gap in its
// charts and does not fail the cycle.
func (c *Collector) collectLoad(ctx context.Context) {
	if err := c.collectActiveSessions(ctx); err != nil && ctx.Err() == nil {
		c.metrics.instance.activeSessions.gap()
		c.Limit("mssql:active-sessions", 1, time.Hour).Warningf("%v", err)
	}
	if err := c.collectSchedulers(ctx); err != nil && ctx.Err() == nil {
		c.metrics.instance.tasksWaiting.gap()
		c.metrics.instance.workers.gap()
		c.Limit("mssql:schedulers", 1, time.Hour).Warningf("%v", err)
	}
}

func (c *Collector) collectActiveSessions(ctx context.Context) error {
	type session struct {
		user     bool
		activity activity
	}
	sessions := make(map[int64]session)
	err := c.queryRows(ctx, queryActiveSessions, "active sessions", func(rows *sql.Rows) error {
		var id int64
		var user bool
		var waitType string
		if err := rows.Scan(&id, &user, &waitType); err != nil {
			return err
		}

		s, ok := sessions[id]
		if !ok {
			s.activity = activityNone
		}
		s.user = s.user || user
		s.activity = min(s.activity, activityOf(waitType))
		sessions[id] = s
		return nil
	})
	if err != nil {
		return err
	}

	var counts [activityNone]float64
	for _, s := range sessions {
		if s.user && s.activity != activityNone {
			counts[s.activity]++
		}
	}
	c.metrics.instance.activeSessions.observe(counts[:]...)
	return nil
}

func (c *Collector) collectSchedulers(ctx context.Context) error {
	query := querySchedulers
	if !c.currentServerInfo().hasProcessCPU() {
		query = querySchedulersWithoutCPU
	}
	var userMS, kernelMS sql.NullInt64
	var runnable, queued, workers, maxWorkers int64
	err := c.queryRow(ctx, query, "schedulers",
		&userMS, &kernelMS, &runnable, &queued, &workers, &maxWorkers)
	if err != nil {
		return err
	}

	m := &c.metrics.instance
	if userMS.Valid && kernelMS.Valid {
		m.cpuUser.ObserveTotal(float64(userMS.Int64))
		m.cpuSystem.ObserveTotal(float64(kernelMS.Int64))
	}
	m.tasksWaiting.observe(float64(runnable), float64(queued))
	// The limit can change online. The alert needs the percentage at each sample.
	used := math.NaN()
	if maxWorkers > 0 {
		used = 100 * float64(workers) / float64(maxWorkers)
	}
	m.workers.observe(float64(workers), float64(maxWorkers), used)
	return nil
}
