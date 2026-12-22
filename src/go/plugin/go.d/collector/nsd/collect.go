// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package nsd

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) readStats(ctx context.Context) (statistics, error) {
	if err := ctx.Err(); err != nil {
		return statistics{}, err
	}
	data, err := c.exec.stats()
	if err != nil {
		return statistics{}, fmt.Errorf("nsd-control stats_noreset: %w", err)
	}
	if len(data) == 0 {
		return statistics{}, errors.New("empty stats response")
	}

	stats := newStatistics()
	found := false
	for line := range strings.Lines(string(data)) {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		v, ok := parseStat(key, value)
		if !ok {
			continue
		}
		// Any numeric statistic confirms the response, even if it is not charted.
		found = true
		stats.set(key, v)
	}
	if err := ctx.Err(); err != nil {
		return statistics{}, err
	}
	if !found {
		return statistics{}, errors.New("unexpected stats response: no metrics found")
	}
	return stats, nil
}

func parseStat(key, value string) (metrix.SampleValue, bool) {
	if key == "time.boot" {
		seconds, err := strconv.ParseFloat(value, 64)
		return math.Trunc(seconds), err == nil && !math.IsNaN(seconds) && !math.IsInf(seconds, 0)
	}
	v, err := strconv.ParseInt(value, 10, 64)
	return float64(v), err == nil
}

type statistics struct {
	types, opcodes, classes, rcodes, server map[string]metrix.SampleValue
}

func newStatistics() statistics {
	// NSD omits zero counts in breakdowns. Missing server statistics are unavailable.
	fields := func(names []string, missing metrix.SampleValue) map[string]metrix.SampleValue {
		values := make(map[string]metrix.SampleValue, len(names))
		for _, name := range names {
			values[name] = missing
		}
		return values
	}
	return statistics{
		types:   fields(queryTypes, 0),
		opcodes: fields(queryOpcodes, 0),
		classes: fields(queryClasses, 0),
		rcodes:  fields(answerRcodes, 0),
		server:  fields(serverFields, math.NaN()),
	}
}

func (s statistics) set(key string, value metrix.SampleValue) {
	i := strings.LastIndexByte(key, '.')
	if i < 0 {
		return
	}
	name := key[i+1:]
	var fields map[string]metrix.SampleValue
	switch key[:i] {
	case "num.type":
		fields = s.types
	case "num.opcode":
		fields = s.opcodes
	case "num.class":
		fields = s.classes
	case "num.rcode":
		fields = s.rcodes
	default:
		fields, name = s.server, key
	}
	if _, ok := fields[name]; ok {
		fields[name] = value
	}
}
