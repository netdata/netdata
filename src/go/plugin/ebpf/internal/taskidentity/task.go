// SPDX-License-Identifier: GPL-3.0-or-later

package taskidentity

import (
	"bytes"
	"errors"
	"strconv"
)

type Stat struct {
	Start   uint64 // Boot-relative procfs ticks. Compare only with another procfs observation.
	Comm    string
	Present bool
	Gone    bool // The individual thread is dead or has exited.
	Err     error

	otherThreads bool
}

// ProcessGone reports whether a group leader's stat represents an exited process.
// A zombie leader can remain in procfs while the other threads are still running.
func (s Stat) ProcessGone() bool { return s.Gone && !s.otherThreads }

func parseTaskStat(data []byte) Stat {
	// comm is parenthesized and can contain whitespace and closing parentheses.
	begin := bytes.IndexByte(data, '(')
	end := bytes.LastIndexByte(data, ')')
	if begin < 0 || end <= begin {
		return Stat{Err: errors.New("invalid procfs task stat")}
	}
	// State, num_threads and starttime are fields 3, 20 and 22.
	var state byte
	var otherThreads bool
	field := 3
	for value := range bytes.FieldsSeq(data[end+1:]) {
		switch field {
		case 3:
			if len(value) != 1 {
				return Stat{Err: errors.New("invalid procfs task state")}
			}
			state = value[0]
		case 20:
			if state == 'Z' {
				count, err := strconv.ParseUint(string(value), 10, 64)
				if err != nil {
					return Stat{Err: err}
				}
				otherThreads = count > 1
			}
		case 22:
			start, err := strconv.ParseUint(string(value), 10, 64)
			if err != nil {
				return Stat{Err: err}
			}
			return Stat{
				Start:        start,
				Comm:         string(data[begin+1 : end]),
				Present:      true,
				Gone:         state == 'Z' || state == 'X' || state == 'x',
				otherThreads: otherThreads,
			}
		}
		field++
	}
	return Stat{Err: errors.New("incomplete procfs task stat")}
}
