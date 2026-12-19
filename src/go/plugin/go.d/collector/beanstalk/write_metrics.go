// SPDX-License-Identifier: GPL-3.0-or-later

package beanstalk

import (
	"math"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *metrics) writeServer(s *beanstalkdStats) {
	m.jobs.ObserveFields(map[string]metrix.SampleValue{
		"ready":    float64(s.CurrentJobsReady),
		"buried":   float64(s.CurrentJobsBuried),
		"urgent":   float64(s.CurrentJobsUrgent),
		"delayed":  float64(s.CurrentJobsDelayed),
		"reserved": float64(s.CurrentJobsReserved),
	})
	m.totalJobs.ObserveTotal(float64(s.TotalJobs))
	m.jobTimeouts.ObserveTotal(float64(s.JobTimeouts))
	m.currentTubes.Observe(float64(s.CurrentTubes))
	m.commands.ObserveTotalFields(map[string]metrix.SampleValue{
		"put":                  float64(s.CmdPut),
		"peek":                 float64(s.CmdPeek),
		"peek_ready":           float64(s.CmdPeekReady),
		"peek_delayed":         float64(s.CmdPeekDelayed),
		"peek_buried":          float64(s.CmdPeekBuried),
		"reserve":              float64(s.CmdReserve),
		"reserve_with_timeout": float64(s.CmdReserveWithTimeout),
		"touch":                float64(s.CmdTouch),
		"use":                  float64(s.CmdUse),
		"watch":                float64(s.CmdWatch),
		"ignore":               float64(s.CmdIgnore),
		"delete":               float64(s.CmdDelete),
		"release":              float64(s.CmdRelease),
		"bury":                 float64(s.CmdBury),
		"kick":                 float64(s.CmdKick),
		"stats":                float64(s.CmdStats),
		"stats_job":            float64(s.CmdStatsJob),
		"stats_tube":           float64(s.CmdStatsTube),
		"list_tubes":           float64(s.CmdListTubes),
		"list_tube_used":       float64(s.CmdListTubeUsed),
		"list_tubes_watched":   float64(s.CmdListTubesWatched),
		"pause_tube":           float64(s.CmdPauseTube),
	})
	m.connections.ObserveFields(map[string]metrix.SampleValue{
		"connections": float64(s.CurrentConnections),
		"producers":   float64(s.CurrentProducers),
		"workers":     float64(s.CurrentWorkers),
		"waiting":     float64(s.CurrentWaiting),
	})
	m.totalConnections.ObserveTotal(float64(s.TotalConnections))
	m.binlog.ObserveTotalFields(map[string]metrix.SampleValue{
		"written":  float64(s.BinlogRecordsWritten),
		"migrated": float64(s.BinlogRecordsMigrated),
	})
	m.cpu.ObserveTotalFields(map[string]metrix.SampleValue{
		"utime": math.Trunc(s.RusageUtime * millisecondsPerSecond),
		"stime": math.Trunc(s.RusageStime * millisecondsPerSecond),
	})
	m.uptime.Observe(float64(s.Uptime))
}

type tube struct {
	name   string
	labels metrix.LabelSet
	seen   bool
}

// trackTube keeps the first owner of a chart ID. Otherwise the planner would sum
// different tubes such as app.one and app_one into the same chart.
func (c *Collector) trackTube(name string) *tube {
	key := strings.ReplaceAll(name, ".", "_")
	t := c.tubes[key]
	if t == nil {
		t = &tube{
			name: name,
			labels: c.metrics.meter.LabelSet(metrix.Label{
				Key:   "tube_name",
				Value: name,
			}),
		}
		c.tubes[key] = t
	} else if t.name != name {
		c.Limit("beanstalk:duplicate-tube", 1, time.Hour).
			Warningf("skipping tube %q: its chart ID is taken by %q", name, t.name)
		return nil
	}
	return t
}

func (c *Collector) writeTubes(readings []*tubeStats, complete bool) {
	for _, s := range readings {
		if t := c.trackTube(s.Name); t != nil {
			t.seen = true
			c.metrics.writeTube(s, t.labels)
		}
	}

	for key, t := range c.tubes {
		switch {
		case t.seen:
			t.seen = false
		case complete:
			delete(c.tubes, key)
		default:
			c.metrics.tube.ObservePoint(c.metrics.tubeGap, t.labels)
		}
	}
}

func (m *metrics) writeTube(s *tubeStats, labels metrix.LabelSet) {
	m.tube.ObserveFields(map[string]metrix.SampleValue{
		"current_jobs_ready":    float64(s.CurrentJobsReady),
		"current_jobs_buried":   float64(s.CurrentJobsBuried),
		"current_jobs_urgent":   float64(s.CurrentJobsUrgent),
		"current_jobs_delayed":  float64(s.CurrentJobsDelayed),
		"current_jobs_reserved": float64(s.CurrentJobsReserved),
		"total_jobs":            float64(s.TotalJobs),
		"cmd_delete":            float64(s.CmdDelete),
		"cmd_pause_tube":        float64(s.CmdPauseTube),
		"current_using":         float64(s.CurrentUsing),
		"current_waiting":       float64(s.CurrentWaiting),
		"current_watching":      float64(s.CurrentWatching),
		"pause":                 math.Trunc(s.Pause),
		"pause_time_left":       math.Trunc(s.PauseTimeLeft),
	}, labels)
}
