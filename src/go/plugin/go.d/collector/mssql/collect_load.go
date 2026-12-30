// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"math"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/waitcategory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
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

// collectSessionActivity writes the blocked and the active sessions.
func (c *Collector) collectSessionActivity(ctx context.Context) error {
	var sessions mssqlfunc.SessionActivity
	err := c.query(ctx, "session activity", func(ctx context.Context) (err error) {
		sessions, err = mssqlfunc.ReadSessionActivity(ctx, c.conn)
		return err
	})
	if err != nil {
		return err
	}

	m := &c.metrics.instance
	m.blocked.ObserveOptional(map[string]float64{"processes": float64(sessions.Blocked)})
	m.longestBlock.ObserveOptional(map[string]float64{"duration": sessions.LongestWait.Seconds()})
	counts := make(map[string]float64, len(activityDimensions))
	for _, dimension := range activityDimensions {
		counts[dimension] = 0
	}
	for _, activity := range sessions.Requests {
		if activity != waitcategory.ActivityIdle {
			counts[activityDimensions[activity]]++
		}
	}
	m.activeSessions.ObserveOptional(counts)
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
	if err != nil {
		return err
	}

	m := &c.metrics.instance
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
