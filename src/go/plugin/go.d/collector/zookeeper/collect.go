// SPDX-License-Identifier: GPL-3.0-or-later

package zookeeper

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
)

type mntrStats struct {
	readings           map[string]float64
	serverState        string
	maxFileDescriptors float64
}

func (c *Collector) readMntr(ctx context.Context) (*mntrStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lines, err := c.fetch("mntr")
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("fetch mntr: %w", err)
	}
	switch len(lines) {
	case 0:
		return nil, errors.New("'mntr' command returned empty response")
	case 1:
		// A server that disallows mntr returns a single line explaining the refusal.
		return nil, fmt.Errorf("'mntr' command returned bad response: %s", lines[0])
	}

	stats := &mntrStats{
		readings:           make(map[string]float64, len(readingFields)),
		maxFileDescriptors: math.NaN(),
	}
	for _, field := range readingFields {
		stats.readings[field] = math.NaN()
	}

	var found bool
	for _, line := range lines {
		if stats.parseLine(line) {
			found = true
		}
	}
	if !found {
		return nil, errors.New("'mntr' command: failed to parse response")
	}
	return stats, ctx.Err()
}

// mntr uses a tab between the key and value. Also accept other whitespace
// separators, but reject lines with more than two fields.
func mntrPair(line string) (string, string, bool) {
	if name, raw, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok {
		raw = strings.TrimSpace(raw)
		return strings.TrimSpace(name), raw, !strings.ContainsFunc(raw, unicode.IsSpace)
	}
	parts := strings.Fields(line)
	if len(parts) != 2 {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func (s *mntrStats) parseLine(line string) bool {
	name, raw, ok := mntrPair(line)
	if !ok {
		return false
	}
	key, ok := strings.CutPrefix(name, "zk_")
	if !ok {
		return false
	}
	if key == "server_state" {
		s.serverState = raw
		return true
	}
	if _, known := s.readings[key]; !known && key != "max_file_descriptor_count" {
		return false
	}

	value, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return false
	}
	switch key {
	case "min_latency", "avg_latency", "max_latency":
		value *= 1000 // Preserve thousandths of a millisecond on the integer chart.
	case "uptime":
		value /= 1000 // Milliseconds to whole seconds.
	}
	if math.IsNaN(value) || value >= 1<<63 || value < -1<<63 {
		return false
	}
	value = math.Trunc(value)
	if key == "max_file_descriptor_count" {
		s.maxFileDescriptors = value
	} else {
		s.readings[key] = value
	}
	return true
}
