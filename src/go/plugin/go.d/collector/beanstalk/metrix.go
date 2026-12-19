// SPDX-License-Identifier: GPL-3.0-or-later

package beanstalk

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type metrics struct {
	meter            metrix.SnapshotMeter
	jobs             metrix.SnapshotMeasureSetGauge
	totalJobs        metrix.SnapshotCounter
	jobTimeouts      metrix.SnapshotCounter
	currentTubes     metrix.SnapshotGauge
	commands         metrix.SnapshotMeasureSetCounter
	connections      metrix.SnapshotMeasureSetGauge
	totalConnections metrix.SnapshotCounter
	binlog           metrix.SnapshotMeasureSetCounter
	cpu              metrix.SnapshotMeasureSetCounter
	uptime           metrix.SnapshotGauge

	tube    metrix.SnapshotMeasureSetGauge
	tubeGap metrix.MeasureSetPoint
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")

	// Only snapshot measure set gauges can keep an unread tube's charts alive with gaps.
	// The template applies incremental to its cumulative job and command counts.
	tubeFields := []string{
		"current_jobs_ready", "current_jobs_buried", "current_jobs_urgent", "current_jobs_delayed", "current_jobs_reserved",
		"total_jobs", "cmd_delete", "cmd_pause_tube", "current_using", "current_waiting", "current_watching",
		"pause", "pause_time_left",
	}
	gap := make([]metrix.SampleValue, len(tubeFields))
	for i := range gap {
		gap[i] = math.NaN()
	}

	return metrics{
		meter: meter,
		jobs: meter.MeasureSetGauge(
			"current_jobs",
			measureFields("ready", "buried", "urgent", "delayed", "reserved"),
		),
		totalJobs:    meter.Counter("total_jobs"),
		jobTimeouts:  meter.Counter("job_timeouts"),
		currentTubes: meter.Gauge("current_tubes"),
		commands: meter.MeasureSetCounter("cmd", measureFields(
			"put", "peek", "peek_ready", "peek_delayed", "peek_buried", "reserve", "reserve_with_timeout",
			"touch", "use", "watch", "ignore", "delete", "release", "bury", "kick", "stats", "stats_job",
			"stats_tube", "list_tubes", "list_tube_used", "list_tubes_watched", "pause_tube",
		)),
		connections: meter.MeasureSetGauge(
			"current",
			measureFields("connections", "producers", "workers", "waiting"),
		),
		totalConnections: meter.Counter("total_connections"),
		binlog:           meter.MeasureSetCounter("binlog_records", measureFields("written", "migrated")),
		cpu:              meter.MeasureSetCounter("rusage", measureFields("utime", "stime")),
		uptime:           meter.Gauge("uptime"),
		tube:             meter.MeasureSetGauge("tube", measureFields(tubeFields...)),
		tubeGap: metrix.MeasureSetPoint{
			Values: gap,
		},
	}
}

func measureFields(names ...string) metrix.InstrumentOption {
	fields := make([]metrix.MeasureFieldSpec, len(names))
	for i, name := range names {
		fields[i].Name = name
	}
	return metrix.WithMeasureSetFields(fields...)
}
