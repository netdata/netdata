// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// One reply is a snapshot. A malformed line or a failed read must not advance discovery or the cache-miss baseline.
func (c *Collector) readStats(ctx context.Context, command string) (*statistics, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.client.Connect(); err != nil {
		return nil, fmt.Errorf("connect to Unbound: %w", err)
	}
	defer func() { _ = c.client.Disconnect() }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	stats := &statistics{
		total:      newFields(workerFields),
		threads:    make(map[string]fields),
		extended:   newFields(extendedFields),
		categories: make(map[category]float64),
		uptime:     math.NaN(),
	}
	var lines int
	var found bool
	err := c.client.Command("UBCT1 "+command+"\n", func(line []byte) (bool, error) {
		lines++
		if err := ctx.Err(); err != nil {
			return false, err
		}
		key, text, ok := strings.Cut(string(line), "=")
		if !ok || key == "" {
			return false, fmt.Errorf("invalid statistics at line %d", lines)
		}
		value, err := strconv.ParseFloat(text, 64)
		// Send recursion times in milliseconds and request list averages in thousandths of a query.
		if strings.HasSuffix(key, ".avg") || strings.HasSuffix(key, ".median") {
			value *= 1000
		}
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			return false, fmt.Errorf("invalid statistic value at line %d", lines)
		}
		if stats.set(key, math.Trunc(value)) {
			found = true
		}
		return true, nil
	})
	if err != nil {
		return nil, fmt.Errorf("Unbound %s: %w", command, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if lines < 2 || !found {
		return nil, errors.New("no usable Unbound statistics")
	}
	return stats, nil
}

// Unbound prints total and threadN fields with the same suffixes, followed by server-wide statistics.
type statistics struct {
	total      fields
	threads    map[string]fields
	uptime     float64
	extended   fields
	categories map[category]float64
	hasRCode   bool
}

type category struct {
	metric string
	name   string
}

type fields map[string]float64

func newFields(names []string) fields {
	f := make(fields, len(names))
	for _, name := range names {
		f[name] = math.NaN()
	}
	return f
}

func (f fields) set(key string, value float64) bool {
	if _, ok := f[key]; !ok {
		return false
	}
	f[key] = value
	return true
}

func (s *statistics) set(key string, value float64) bool {
	prefix, field, _ := strings.Cut(key, ".")
	switch {
	case prefix == "total":
		return s.total.set(field, value)
	case strings.HasPrefix(prefix, "thread"):
		if _, err := strconv.ParseUint(prefix[len("thread"):], 10, 32); err != nil {
			return false
		}
		if s.threads[prefix] == nil {
			s.threads[prefix] = newFields(workerFields)
		}
		return s.threads[prefix].set(field, value)
	case key == "time.up":
		s.uptime = value
		return true
	}
	if s.extended.set(key, value) {
		return true
	}

	// The four sparse categories are the only statistics with input-defined dimension names.
	for _, group := range categoryPrefixes {
		name, ok := strings.CutPrefix(key, group.prefix)
		if !ok {
			continue
		}
		if name == "" || strings.ContainsAny(name, " \t\r\n") {
			return false
		}
		s.categories[category{metric: group.metric, name: name}] = value
		if group.metric == "answer_rcode" {
			s.hasRCode = true
		}
		return true
	}
	return false
}

var categoryPrefixes = []struct{ prefix, metric string }{
	{"num.query.type.", "query_type"},
	{"num.query.class.", "query_class"},
	{"num.query.opcode.", "query_opcode"},
	{"num.answer.rcode.", "answer_rcode"},
}

// Both the probe and scheduled reads can discover charts. Once discovered they stay for the life of the job.
func (c *Collector) discover(s *statistics) error {
	var newThreads []string
	var workers int
	for name, stats := range s.threads {
		if math.IsNaN(stats["num.queries"]) {
			continue
		}
		workers++
		if c.metrics.threads[name] == nil {
			newThreads = append(newThreads, name)
		}
	}
	if workers > 1 && len(newThreads) > 0 {
		slices.Sort(newThreads)
		entries := c.templates.Entries()
		for _, name := range newThreads {
			entries = append(entries, threadTemplate(entries[0].Groups[0], name))
		}
		if err := c.setCharts(entries); err != nil {
			return err
		}
		for _, name := range newThreads {
			c.metrics.addThread(name)
		}
	}
	// Even an idle server prints the standard response codes with extended statistics enabled.
	if s.hasRCode {
		c.extended = true
		for key := range s.categories {
			c.metrics.addCategory(key)
		}
	}
	return nil
}
