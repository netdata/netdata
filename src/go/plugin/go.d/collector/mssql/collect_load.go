// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"math"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/waitcategory"
)

// The first matching activity wins across all requests and workers of a session.
// Waiting for other workers comes last because it says nothing about what holds them up.
var activities = [...]struct{ category, dimension string }{
	{waitcategory.CPU, "cpu"},
	{waitcategory.Lock, "lock"},
	{waitcategory.BufferIO, "buffer_io"},
	{waitcategory.TransactionLogIO, "tran_log_io"},
	{waitcategory.OtherDiskIO, "other_disk_io"},
	{waitcategory.NetworkIO, "network_io"},
	{waitcategory.Latch, "latch"},
	{waitcategory.BufferLatch, "buffer_latch"},
	{waitcategory.Memory, "memory"},
	{waitcategory.Preemptive, "preemptive"},
	{waitcategory.Replication, "replication"},
	{waitcategory.Other, "other"},
	{waitcategory.Parallelism, "parallelism"},
}

const idleActivity = len(activities)

var activityIndex = func() map[string]int {
	index := map[string]int{waitcategory.Idle: idleActivity}
	for i, a := range activities {
		index[a.category] = i
	}
	return index
}()

func activityOf(waitType string) int {
	if i, ok := activityIndex[waitcategory.ForActivity(waitType)]; ok {
		return i
	}
	// The chart groups the less common wait categories together.
	return activityIndex[waitcategory.Other]
}

// The two load queries can succeed independently.
func (c *Collector) collectLoad(ctx context.Context) {
	if err := c.collectActiveSessions(ctx); err != nil && ctx.Err() == nil {
		c.Limit("mssql:active-sessions", 1, time.Hour).Warningf("%v", err)
	}
	if err := c.collectSchedulers(ctx); err != nil && ctx.Err() == nil {
		c.Limit("mssql:schedulers", 1, time.Hour).Warningf("%v", err)
	}
}

func (c *Collector) collectActiveSessions(ctx context.Context) error {
	type session struct {
		user     bool
		activity int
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
			s.activity = idleActivity
		}
		s.user = s.user || user
		s.activity = min(s.activity, activityOf(waitType))
		sessions[id] = s
		return nil
	})
	if err != nil {
		c.metrics.instance.activeSessions.ObserveOptional(nil)
		return err
	}

	counts := make(map[string]float64, len(activities))
	for _, a := range activities {
		counts[a.dimension] = 0
	}
	for _, s := range sessions {
		if s.user && s.activity != idleActivity {
			counts[activities[s.activity].dimension]++
		}
	}
	c.metrics.instance.activeSessions.ObserveOptional(counts)
	return nil
}

type cpuBaseline struct {
	started          time.Time
	userMS, kernelMS int64
}

func (c *Collector) collectSchedulers(ctx context.Context) error {
	query := querySchedulers
	if !c.currentServerInfo().hasProcessCPU() {
		query = querySchedulersWithoutCPU
	}
	var userMS, kernelMS sql.NullInt64
	var runnable, busiest, queued, workers, maxWorkers int64
	var started time.Time
	err := c.queryRow(ctx, query, "schedulers",
		&userMS, &kernelMS, &runnable, &busiest, &queued, &workers, &maxWorkers, &started)
	m := &c.metrics.instance
	if err != nil {
		m.tasksWaiting.ObserveOptional(nil)
		m.workers.ObserveOptional(nil)
		return err
	}

	if userMS.Valid && kernelMS.Valid {
		// A reconnect can land on a server with higher totals. Use the start time
		// from this read so the Agent only sees increases within one server run.
		if !started.Equal(c.cpuBase.started) {
			c.cpuBase = cpuBaseline{started: started, userMS: userMS.Int64, kernelMS: kernelMS.Int64}
		}
		m.cpuUser.ObserveTotal(float64(userMS.Int64 - c.cpuBase.userMS))
		m.cpuSystem.ObserveTotal(float64(kernelMS.Int64 - c.cpuBase.kernelMS))
	}
	m.tasksWaiting.ObserveOptional(map[string]float64{
		"cpu": float64(runnable), "worker_thread": float64(queued), "busiest_scheduler": float64(busiest),
	})
	// The limit can change online. The alert needs the percentage at each sample.
	used := math.NaN()
	if maxWorkers > 0 {
		used = 100 * float64(workers) / float64(maxWorkers)
	}
	m.workers.ObserveOptional(map[string]float64{
		"active": float64(workers), "limit": float64(maxWorkers), "utilization": used,
	})
	return nil
}
