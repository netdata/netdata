// SPDX-License-Identifier: GPL-3.0-or-later

package weblog

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/logs"
)

type (
	Config struct {
		UpdateEvery         int    `yaml:"update_every,omitempty" json:"update_every"`
		AutoDetectionRetry  int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
		Path                string `yaml:"path" json:"path"`
		ExcludePath         string `yaml:"exclude_path,omitempty" json:"exclude_path"`
		logs.ParserConfig   `yaml:",inline" json:""`
		URLPatterns         []userPattern        `yaml:"url_patterns,omitempty" json:"url_patterns"`
		CustomFields        []customField        `yaml:"custom_fields,omitempty" json:"custom_fields"`
		CustomTimeFields    []customTimeField    `yaml:"custom_time_fields,omitempty" json:"custom_time_fields"`
		CustomNumericFields []customNumericField `yaml:"custom_numeric_fields,omitempty" json:"custom_numeric_fields"`
		Histogram           []float64            `yaml:"histogram,omitempty" json:"histogram"`
		GroupRespCodes      bool                 `yaml:"group_response_codes" json:"group_response_codes"`
	}
	userPattern struct {
		Name  string `yaml:"name" json:"name"`
		Match string `yaml:"match" json:"match"`
	}
	customField struct {
		Name     string        `yaml:"name" json:"name"`
		Patterns []userPattern `yaml:"patterns" json:"patterns"`
	}
	customTimeField struct {
		Name      string    `yaml:"name" json:"name"`
		Histogram []float64 `yaml:"histogram" json:"histogram"`
	}
	customNumericField struct {
		Name       string `yaml:"name" json:"name"`
		Units      string `yaml:"units" json:"units"`
		Multiplier int    `yaml:"multiplier,omitempty" json:"multiplier,omitempty"`
		Divisor    int    `yaml:"divisor,omitempty" json:"divisor,omitempty"`
	}
)

// validateCharts checks what the configured patterns and fields put into charts: names become chart IDs and dimension
// names, histogram bounds become dimensions, and units are shown on the chart.
func (c Config) validateCharts() error {
	patternName := func(p userPattern) string { return p.Name }

	errs := []error{
		validateNames("url_patterns", c.URLPatterns, patternName),
		validateNames("custom_fields", c.CustomFields, func(f customField) string { return f.Name }),
		validateNames("custom_time_fields", c.CustomTimeFields, func(f customTimeField) string { return f.Name }),
		validateNames("custom_numeric_fields", c.CustomNumericFields, func(f customNumericField) string { return f.Name }),
		validateBounds("histogram", c.Histogram),
	}
	for _, f := range c.CustomFields {
		errs = append(errs, validateNames(fmt.Sprintf("patterns of custom field '%s'", f.Name), f.Patterns, patternName))
	}
	for _, f := range c.CustomNumericFields {
		if f.Units == "" {
			errs = append(errs, fmt.Errorf("custom_numeric_fields: field '%s': 'units' not set", f.Name))
		}
	}
	for _, f := range c.CustomTimeFields {
		errs = append(errs, validateBounds(fmt.Sprintf("histogram of custom time field '%s'", f.Name), f.Histogram))
	}
	return errors.Join(errs...)
}

func validateNames[T any](option string, items []T, nameOf func(T) string) error {
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		name := nameOf(item)
		if name == "" || strings.ContainsFunc(name, unicode.IsSpace) {
			return fmt.Errorf("%s: name '%s' is empty or has a space", option, name)
		}
		if seen[name] {
			return fmt.Errorf("%s: name '%s' is used more than once", option, name)
		}
		seen[name] = true
	}
	return nil
}

func validateBounds(option string, bounds []float64) error {
	for _, bound := range bounds {
		if math.IsInf(bound, 0) || math.IsNaN(bound) {
			return fmt.Errorf("%s: %v is not a finite number", option, bound)
		}
	}
	return nil
}
