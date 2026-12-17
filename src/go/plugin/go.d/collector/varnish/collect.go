// SPDX-License-Identifier: GPL-3.0-or-later

package varnish

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type statistics struct {
	main     readings
	mgt      readings
	backends map[string]readings
	storages map[string]readings
}

type readings map[string]metrix.SampleValue

func newReadings(fields []string) readings {
	values := make(readings, len(fields))
	for _, field := range fields {
		values[field] = math.NaN()
	}
	return values
}

func (c *Collector) readStatistics(ctx context.Context) (*statistics, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := c.exec.statistics(ctx)
	if err != nil {
		return nil, fmt.Errorf("run varnishstat: %w", err)
	}

	stats := &statistics{
		main:     newReadings(mainFields),
		mgt:      newReadings(mgtFields),
		backends: make(map[string]readings),
		storages: make(map[string]readings),
	}
	var found bool
	for line := range bytes.Lines(data) {
		name, value, ok := parseStatistic(line)
		if !ok {
			continue
		}
		if stats.record(name, value) {
			found = true
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("varnishstat: no metrics collected")
	}
	return stats, nil
}

// varnishstat -1 prints a name, an integer value, a rate (or dot) and a description.
func parseStatistic(line []byte) (string, float64, bool) {
	var name, value []byte
	column := 0
	for field := range bytes.FieldsSeq(line) {
		column++
		switch column {
		case 1:
			name = field
		case 2:
			value = field
		case 4:
			n, err := strconv.ParseInt(string(value), 10, 64)
			return string(name), float64(n), err == nil
		}
	}
	return "", 0, false
}

func (s *statistics) record(name string, value float64) bool {
	category, field, ok := strings.Cut(name, ".")
	if !ok {
		return false
	}

	var values readings
	switch category {
	case "MAIN":
		values = s.main
	case "MGT":
		values = s.mgt
	case "SMA", "SMF", "MSE":
		storage, metric, ok := strings.Cut(field, ".")
		if !ok || storage == "" {
			return false
		}
		return recordInstance(s.storages, category+"."+storage, storageFields, metric, value)
	case "VBE":
		// Varnish 4.0's VBE.<backend>(...).<metric> format has no VCL.
		vcl, rest, ok := strings.Cut(field, ".")
		if !ok || vcl == "" {
			return false
		}
		backend, metric, ok := strings.Cut(rest, ".")
		if !ok || backend == "" {
			return false
		}
		return recordInstance(s.backends, vcl+"."+backend, backendFields, metric, value)
	default:
		return false
	}
	if _, ok := values[field]; !ok {
		return false
	}
	values[field] = value
	return true
}

func recordInstance(instances map[string]readings, id string, fields []string, field string, value float64) bool {
	if !slices.Contains(fields, field) {
		return false
	}
	if instances[id] == nil {
		instances[id] = newReadings(fields)
	}
	instances[id][field] = value
	return true
}
