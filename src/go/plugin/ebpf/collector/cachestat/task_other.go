// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux

package cachestat

import "errors"

func readTaskStat(uint32, uint32) taskStat {
	return taskStat{err: errors.New("per-PID page cache activity requires Linux")}
}

func publicationTime() (uint64, error) {
	return 0, errors.New("per-PID page cache activity requires Linux")
}
