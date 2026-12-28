// SPDX-License-Identifier: GPL-3.0-or-later

package weblog

import (
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/logs"
)

type pattern struct {
	name string
	matcher.Matcher
}

func newPatterns(cfg []userPattern) ([]*pattern, error) {
	patterns := make([]*pattern, 0, len(cfg))
	for i, up := range cfg {
		if up.Name == "" || up.Match == "" {
			return nil, fmt.Errorf("pattern %d: 'name' and 'match' are required", i+1)
		}
		m, err := matcher.Parse(up.Match)
		if err != nil {
			return nil, fmt.Errorf("pattern '%s': match '%s': %w", up.Name, up.Match, err)
		}
		patterns = append(patterns, &pattern{
			name:    up.Name,
			Matcher: m,
		})
	}
	return patterns, nil
}

func (c *Collector) initURLPatterns() (err error) {
	c.urlPatterns, err = newPatterns(c.URLPatterns)
	return err
}

func (c *Collector) initCustomFields() error {
	c.customFields = make(map[string][]*pattern, len(c.CustomFields))
	for i, f := range c.CustomFields {
		if f.Name == "" {
			return fmt.Errorf("field %d: 'name' not set", i+1)
		}
		patterns, err := newPatterns(f.Patterns)
		if err != nil {
			return fmt.Errorf("field '%s': %w", f.Name, err)
		}
		if len(patterns) == 0 {
			continue
		}
		c.customFields[f.Name] = patterns
		c.line.keepCustomField(f.Name)
	}
	return nil
}

func (c *Collector) initCustomTimeFields() error {
	for i, f := range c.CustomTimeFields {
		if f.Name == "" {
			return fmt.Errorf("field %d: 'name' not set", i+1)
		}
		c.line.keepCustomField(f.Name)
	}
	return nil
}

func (c *Collector) initCustomNumericFields() error {
	for i := range c.CustomNumericFields {
		f := &c.CustomNumericFields[i]
		if f.Name == "" {
			return fmt.Errorf("field %d: 'name' not set", i+1)
		}
		if f.Units == "" {
			return fmt.Errorf("field '%s': 'units' not set", f.Name)
		}
		if f.Multiplier <= 0 {
			f.Multiplier = 1
		}
		if f.Divisor <= 0 {
			f.Divisor = 1
		}
		c.line.keepCustomField(f.Name)
	}
	return nil
}

func (c *Collector) openLog() error {
	c.closeLog()

	file, err := logs.Open(c.Path, c.ExcludePath, c.Logger)
	if err != nil {
		if errors.Is(err, logs.ErrNoMatchedFile) {
			return fmt.Errorf("open log: %w (path '%s', exclude_path '%s')", err, c.Path, c.ExcludePath)
		}
		return fmt.Errorf("open log: %w", err)
	}
	c.Debugf("reading log file '%s'", file.CurrentFilename())
	c.file = file
	return nil
}

func (c *Collector) closeLog() {
	if c.file != nil {
		_ = c.file.Close()
	}
}

// initMetrics creates the charts and metrics for the fields of the sampled line.
func (c *Collector) initMetrics() error {
	cfg := c.Config
	if !c.line.hasCustomFields() {
		cfg.CustomFields, cfg.CustomTimeFields, cfg.CustomNumericFields = nil, nil, nil
	}
	if err := cfg.validateCharts(); err != nil {
		return err
	}

	template, err := buildChartTemplate(cfg)
	if err != nil {
		return fmt.Errorf("chart template: %w", err)
	}
	c.chartTemplate = template
	c.metrics = newCollectorMetrics(c.store, cfg, c.line)
	return nil
}
