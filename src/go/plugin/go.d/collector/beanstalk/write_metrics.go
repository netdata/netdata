// SPDX-License-Identifier: GPL-3.0-or-later

package beanstalk

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// writeMetrics writes the server and the tubes read. allTubesRead means that no tube query failed: the tracked tubes
// that were not read are gone, and stop being tracked, so their charts are removed. Otherwise they get gaps.
func (c *Collector) writeMetrics(server *serverStats, tubes []*tubeStats, allTubesRead bool) {
	c.serverMetrics.write(server)

	for _, stats := range tubes {
		if tube := c.trackTube(stats.Name); tube != nil {
			tube.read = true
			c.tubeMetrics.write(stats, tube.labels)
		}
	}

	for key, tube := range c.trackedTubes {
		switch {
		case tube.read:
			tube.read = false
		case allTubesRead:
			delete(c.trackedTubes, key)
		default:
			c.tubeMetrics.writeGap(tube.labels)
		}
	}
}

func (m *serverMetrics) write(s *serverStats) {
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

func (m *tubeMetrics) write(s *tubeStats, labels metrix.LabelSet) {
	m.readings.ObserveFields(map[string]metrix.SampleValue{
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

func (m *tubeMetrics) writeGap(labels metrix.LabelSet) {
	m.readings.ObservePoint(m.gap, labels)
}
