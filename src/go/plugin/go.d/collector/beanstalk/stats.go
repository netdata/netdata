// SPDX-License-Identifier: GPL-3.0-or-later

package beanstalk

import (
	"errors"
	"math"

	"gopkg.in/yaml.v2"
)

// serverStats is the reply to stats.
// https://github.com/beanstalkd/beanstalkd/blob/91c54fc05dc759ef27459ce4383934e1a4f2fb4b/doc/protocol.txt#L553
type serverStats struct {
	CurrentJobsUrgent     int64   `yaml:"current-jobs-urgent"`
	CurrentJobsReady      int64   `yaml:"current-jobs-ready"`
	CurrentJobsReserved   int64   `yaml:"current-jobs-reserved"`
	CurrentJobsDelayed    int64   `yaml:"current-jobs-delayed"`
	CurrentJobsBuried     int64   `yaml:"current-jobs-buried"`
	CmdPut                int64   `yaml:"cmd-put"`
	CmdPeek               int64   `yaml:"cmd-peek"`
	CmdPeekReady          int64   `yaml:"cmd-peek-ready"`
	CmdPeekDelayed        int64   `yaml:"cmd-peek-delayed"`
	CmdPeekBuried         int64   `yaml:"cmd-peek-buried"`
	CmdReserve            int64   `yaml:"cmd-reserve"`
	CmdReserveWithTimeout int64   `yaml:"cmd-reserve-with-timeout"`
	CmdTouch              int64   `yaml:"cmd-touch"`
	CmdUse                int64   `yaml:"cmd-use"`
	CmdWatch              int64   `yaml:"cmd-watch"`
	CmdIgnore             int64   `yaml:"cmd-ignore"`
	CmdDelete             int64   `yaml:"cmd-delete"`
	CmdRelease            int64   `yaml:"cmd-release"`
	CmdBury               int64   `yaml:"cmd-bury"`
	CmdKick               int64   `yaml:"cmd-kick"`
	CmdStats              int64   `yaml:"cmd-stats"`
	CmdStatsJob           int64   `yaml:"cmd-stats-job"`
	CmdStatsTube          int64   `yaml:"cmd-stats-tube"`
	CmdListTubes          int64   `yaml:"cmd-list-tubes"`
	CmdListTubeUsed       int64   `yaml:"cmd-list-tube-used"`
	CmdListTubesWatched   int64   `yaml:"cmd-list-tubes-watched"`
	CmdPauseTube          int64   `yaml:"cmd-pause-tube"`
	JobTimeouts           int64   `yaml:"job-timeouts"`
	TotalJobs             int64   `yaml:"total-jobs"`
	CurrentTubes          int64   `yaml:"current-tubes"`
	CurrentConnections    int64   `yaml:"current-connections"`
	CurrentProducers      int64   `yaml:"current-producers"`
	CurrentWorkers        int64   `yaml:"current-workers"`
	CurrentWaiting        int64   `yaml:"current-waiting"`
	TotalConnections      int64   `yaml:"total-connections"`
	RusageUtime           float64 `yaml:"rusage-utime"`
	RusageStime           float64 `yaml:"rusage-stime"`
	Uptime                int64   `yaml:"uptime"`
	BinlogRecordsWritten  int64   `yaml:"binlog-records-written"`
	BinlogRecordsMigrated int64   `yaml:"binlog-records-migrated"`
}

// tubeStats is the reply to stats-tube.
// https://github.com/beanstalkd/beanstalkd/blob/91c54fc05dc759ef27459ce4383934e1a4f2fb4b/doc/protocol.txt#L497
type tubeStats struct {
	Name                string  `yaml:"name"`
	CurrentJobsUrgent   int64   `yaml:"current-jobs-urgent"`
	CurrentJobsReady    int64   `yaml:"current-jobs-ready"`
	CurrentJobsReserved int64   `yaml:"current-jobs-reserved"`
	CurrentJobsDelayed  int64   `yaml:"current-jobs-delayed"`
	CurrentJobsBuried   int64   `yaml:"current-jobs-buried"`
	TotalJobs           int64   `yaml:"total-jobs"`
	CurrentUsing        int64   `yaml:"current-using"`
	CurrentWaiting      int64   `yaml:"current-waiting"`
	CurrentWatching     int64   `yaml:"current-watching"`
	Pause               float64 `yaml:"pause"`
	CmdDelete           int64   `yaml:"cmd-delete"`
	CmdPauseTube        int64   `yaml:"cmd-pause-tube"`
	PauseTimeLeft       float64 `yaml:"pause-time-left"`
}

// CPU times are charted in milliseconds.
const millisecondsPerSecond = 1000

func parseServerStats(data []byte) (*serverStats, error) {
	var stats serverStats
	if err := yaml.Unmarshal(data, &stats); err != nil {
		return nil, err
	}

	if !fitsInt64(stats.RusageUtime*millisecondsPerSecond) || !fitsInt64(stats.RusageStime*millisecondsPerSecond) {
		return nil, errors.New("invalid CPU time")
	}

	return &stats, nil
}

func parseTubeStats(data []byte) (*tubeStats, error) {
	var stats tubeStats
	if err := yaml.Unmarshal(data, &stats); err != nil {
		return nil, err
	}

	if !fitsInt64(stats.Pause) || !fitsInt64(stats.PauseTimeLeft) {
		return nil, errors.New("invalid tube pause time")
	}

	return &stats, nil
}

// fitsInt64 reports whether a duration can be charted: YAML accepts NaN and infinities, and charts take integers.
func fitsInt64(v float64) bool {
	return v >= math.MinInt64 && v < -float64(math.MinInt64)
}
