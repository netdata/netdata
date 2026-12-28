// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"math"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/waitcategory"
)

// activityDimensions has the dimensions of the active sessions chart. Idle sessions have none.
var activityDimensions = [...]string{
	waitcategory.ActivityCPU:              "cpu",
	waitcategory.ActivityLock:             "lock",
	waitcategory.ActivityBufferIO:         "buffer_io",
	waitcategory.ActivityTransactionLogIO: "tran_log_io",
	waitcategory.ActivityOtherDiskIO:      "other_disk_io",
	waitcategory.ActivityNetworkIO:        "network_io",
	waitcategory.ActivityLatch:            "latch",
	waitcategory.ActivityBufferLatch:      "buffer_latch",
	waitcategory.ActivityMemory:           "memory",
	waitcategory.ActivityPreemptive:       "preemptive",
	waitcategory.ActivityReplication:      "replication",
	waitcategory.ActivityOther:            "other",
	waitcategory.ActivityParallelism:      "parallelism",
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
		activity waitcategory.Activity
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
			s.activity = waitcategory.ActivityIdle
		}
		s.user = s.user || user
		s.activity = min(s.activity, waitcategory.ActivityOf(waitType))
		sessions[id] = s
		return nil
	})
	if err != nil {
		c.metrics.instance.activeSessions.ObserveOptional(nil)
		return err
	}

	counts := make(map[string]float64, len(activityDimensions))
	for _, dimension := range activityDimensions {
		counts[dimension] = 0
	}
	for _, s := range sessions {
		if s.user && s.activity != waitcategory.ActivityIdle {
			counts[activityDimensions[s.activity]]++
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
	m.workers.ObserveOptional(map[string]float64{"active": float64(workers), "utilization": used})
	return nil
}
