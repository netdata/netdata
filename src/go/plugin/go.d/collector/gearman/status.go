// SPDX-License-Identifier: GPL-3.0-or-later

package gearman

import (
	"fmt"
	"strconv"
	"strings"
)

// functionStatus is a row of the status reply.
type functionStatus struct {
	name    string
	jobs    int64 // running and waiting
	running int64
	workers int64 // workers that can run the function, idle or busy
}

// functionPriorityStatus is a row of the prioritystatus reply: the waiting jobs of a function by priority.
type functionPriorityStatus struct {
	name   string
	high   int64
	normal int64
	low    int64
}

const columnSeparator = "\t"

// parseStatusRow returns nil for a line that is not a complete row.
func parseStatusRow(row string) (*functionStatus, error) {
	name, counts, err := parseRow(row, "total", "running", "available workers")
	if err != nil || counts == nil {
		return nil, err
	}

	return &functionStatus{
		name:    name,
		jobs:    counts[0],
		running: counts[1],
		workers: counts[2],
	}, nil
}

// parsePriorityStatusRow returns nil for a line that is not a complete row. It ignores the workers, which the status
// reply has too.
func parsePriorityStatusRow(row string) (*functionPriorityStatus, error) {
	name, counts, err := parseRow(row, "high", "normal", "low", "available workers")
	if err != nil || counts == nil {
		return nil, err
	}

	return &functionPriorityStatus{
		name:   name,
		high:   counts[0],
		normal: counts[1],
		low:    counts[2],
	}, nil
}

// parseRow returns the function name of a row and the counts in its columns. A name can contain any character, so the
// columns are read from the end. A name with a line break makes a line without all columns: its counts are nil.
func parseRow(row string, columns ...string) (string, []int64, error) {
	fields := strings.Split(row, columnSeparator)
	nameEnd := len(fields) - len(columns)
	if nameEnd < 1 {
		return "", nil, nil
	}

	name := strings.Join(fields[:nameEnd], columnSeparator)
	counts := make([]int64, len(columns))
	for i, column := range columns {
		count, err := strconv.ParseInt(fields[nameEnd+i], 10, 64)
		if err != nil {
			return "", nil, fmt.Errorf("function %q: %s count: %w", name, column, err)
		}
		counts[i] = count
	}

	return name, counts, nil
}
