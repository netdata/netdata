// SPDX-License-Identifier: GPL-3.0-or-later

package gearman

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

type serverStats struct {
	status   []functionRow
	priority []functionRow
}

type functionRow struct {
	name   string
	counts [3]int64
	owner  *functionOwner
}

func (c *Collector) poll(ctx context.Context) (serverStats, error) {
	var stats serverStats
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	if c.conn == nil {
		conn := c.newConn(c.Config)
		if err := conn.connect(); err != nil {
			return stats, cmp.Or(ctx.Err(), fmt.Errorf("connect: %w", err))
		}
		c.conn = conn
	}

	status, err := c.conn.queryStatus()
	if err != nil {
		c.Cleanup(ctx)
		return stats, cmp.Or(ctx.Err(), fmt.Errorf("query status: %w", err))
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	priority, err := c.conn.queryPriorityStatus()
	if err != nil {
		c.Cleanup(ctx)
		return stats, cmp.Or(ctx.Err(), fmt.Errorf("query prioritystatus: %w", err))
	}

	if err := ctx.Err(); err != nil {
		return stats, err
	}

	stats.status, err = parseRows(status, []string{"queued", "running", "available"})
	if err != nil {
		return stats, fmt.Errorf("parse status: %w", err)
	}
	stats.priority, err = parseRows(priority, []string{"high", "normal", "low", "available"})
	if err != nil {
		return stats, fmt.Errorf("parse prioritystatus: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}

	// Establish chart ownership during detection too, but only after both replies are valid.
	c.bindFunctions(stats)
	return stats, nil
}

// Both commands report three counts after a possibly multi-word function name.
// prioritystatus also repeats the worker count, which we take only from status.
func parseRows(data []byte, columns []string) ([]functionRow, error) {
	rows := make([]functionRow, 0, bytes.Count(data, []byte("\n")))
	fields := make([]string, len(columns))
	for line := range bytes.Lines(data) {
		if bytes.Equal(bytes.TrimSpace(line), []byte(".")) {
			return rows, nil
		}
		name := splitRow(string(line), fields)
		if name == "" {
			// Gearman can list old functions without statistics.
			continue
		}

		row := functionRow{
			name: name,
		}
		for i := range row.counts {
			v, err := strconv.ParseInt(fields[i], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%s count: %w", columns[i], err)
			}
			row.counts[i] = v
		}
		rows = append(rows, row)
	}
	return nil, errors.New("missing response terminator")
}

// Read the fixed columns from the right. Gearman separates them with tabs,
// so even spaces next to the first tab belong to the function name.
func splitRow(line string, fields []string) string {
	for i := len(fields) - 1; i >= 0; i-- {
		line = strings.TrimRightFunc(line, unicode.IsSpace)
		idx := strings.LastIndexFunc(line, unicode.IsSpace)
		if idx < 0 {
			return ""
		}
		fields[i] = strings.TrimSpace(line[idx:])
		if i == 0 && line[idx] == '\t' {
			return line[:idx]
		}
		line = line[:idx]
	}
	// Also accept space-aligned output where padding is indistinguishable from the name.
	return strings.TrimSpace(line)
}
