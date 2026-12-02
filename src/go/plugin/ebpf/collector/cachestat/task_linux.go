// SPDX-License-Identifier: GPL-3.0-or-later

package cachestat

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

func readTaskStat(tgid, tid uint32) taskStat {
	pid := strconv.FormatUint(uint64(tgid), 10)
	thread := strconv.FormatUint(uint64(tid), 10)
	path := "/proc/" + pid
	if tid != tgid {
		path += "/task/" + thread
	}
	data, err := os.ReadFile(path + "/stat")
	if err == nil {
		return parseTaskStat(data)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return taskStat{err: err}
	}

	// hidepid can make a live task invisible. Only evict when the TID is
	// dead or belongs to a different process than the kernel slot records.
	if errors.Is(unix.Kill(int(tid), 0), unix.ESRCH) {
		return taskStat{gone: true}
	}
	status, err := os.ReadFile("/proc/" + thread + "/status")
	if err == nil {
		for line := range bytes.Lines(status) {
			if value, ok := bytes.CutPrefix(line, []byte("Tgid:")); ok {
				actual, parseErr := strconv.ParseUint(string(bytes.TrimSpace(value)), 10, 32)
				if parseErr != nil {
					return taskStat{err: parseErr}
				}
				if uint32(actual) != tgid {
					return taskStat{gone: true}
				}
				break
			}
		}
	}
	return taskStat{err: fmt.Errorf("cannot verify task %d in process %d", tid, tgid)}
}

func publicationTime() (uint64, error) {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return 0, err
	}
	return uint64(ts.Nano()), nil
}
