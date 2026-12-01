// SPDX-License-Identifier: GPL-3.0-or-later

package cachestat

import (
	"bytes"
	"errors"
	"strconv"
)

// start is the task's boot-relative start time in procfs ticks. Only compare
// it to another procfs observation, never to the BPF monotonic timestamp.
type taskStat struct {
	start   uint64
	present bool
	gone    bool
	err     error
}

func parseTaskStat(data []byte) taskStat {
	// comm is parenthesized and can contain whitespace and closing parentheses.
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return taskStat{err: errors.New("invalid procfs task stat")}
	}
	// State and starttime are fields 3 and 22. Stop there without allocating a
	// slice for every field of every task on each scan.
	var state byte
	field := 3
	for value := range bytes.FieldsSeq(data[end+1:]) {
		switch field {
		case 3:
			if len(value) != 1 {
				return taskStat{err: errors.New("invalid procfs task state")}
			}
			state = value[0]
		case 22:
			start, err := strconv.ParseUint(string(value), 10, 64)
			if err != nil {
				return taskStat{err: err}
			}
			return taskStat{start: start, present: true, gone: state == 'Z' || state == 'X' || state == 'x'}
		}
		field++
	}
	return taskStat{err: errors.New("incomplete procfs task stat")}
}
