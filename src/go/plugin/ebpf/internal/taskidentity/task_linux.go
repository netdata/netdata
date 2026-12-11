// SPDX-License-Identifier: GPL-3.0-or-later

package taskidentity

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

func Read(tgid, tid uint32) Stat {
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
		return Stat{Err: err}
	}

	// hidepid can make a live task invisible. Only evict when the TID is
	// dead or belongs to a different process than the kernel slot records.
	if errors.Is(unix.Kill(int(tid), 0), unix.ESRCH) {
		return Stat{Gone: true}
	}
	status, err := os.ReadFile("/proc/" + thread + "/status")
	if err == nil {
		for line := range bytes.Lines(status) {
			if value, ok := bytes.CutPrefix(line, []byte("Tgid:")); ok {
				actual, parseErr := strconv.ParseUint(string(bytes.TrimSpace(value)), 10, 32)
				if parseErr != nil {
					return Stat{Err: parseErr}
				}
				if uint32(actual) != tgid {
					return Stat{Gone: true}
				}
				break
			}
		}
	}
	return Stat{Err: fmt.Errorf("cannot verify task %d in process %d", tid, tgid)}
}

// PublicationTime returns CLOCK_BOOTTIME nanoseconds for the v6 freshness
// token. It includes suspend time and shares the shipped writer's clock.
func PublicationTime() (uint64, error) {
	return clockTime(unix.CLOCK_BOOTTIME)
}

// EventTime returns CLOCK_MONOTONIC nanoseconds in the same clock domain
// as the timestamps in BPF ring events.
func EventTime() (uint64, error) {
	return clockTime(unix.CLOCK_MONOTONIC)
}

func clockTime(clockID int32) (uint64, error) {
	var ts unix.Timespec
	if err := unix.ClockGettime(clockID, &ts); err != nil {
		return 0, err
	}
	return uint64(ts.Nano()), nil
}
