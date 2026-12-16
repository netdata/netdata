// SPDX-License-Identifier: GPL-3.0-or-later

package sqlfunc

import (
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

const (
	defaultFunctionLimit = 100
	maxFunctionLimit     = 10000
)

type Config struct {
	ID              string                  `yaml:"id"                          json:"id"`
	Name            string                  `yaml:"name,omitempty"              json:"name,omitempty"`
	Description     string                  `yaml:"description,omitempty"       json:"description,omitempty"`
	Query           string                  `yaml:"query"                       json:"query"`
	Timeout         confopt.Duration        `yaml:"timeout,omitempty"           json:"timeout,omitempty"`
	Limit           int                     `yaml:"limit,omitempty"             json:"limit,omitempty"`
	DefaultSort     string                  `yaml:"default_sort,omitempty"      json:"default_sort,omitempty"`
	DefaultSortDesc *bool                   `yaml:"default_sort_desc,omitempty" json:"default_sort_desc,omitempty"`
	Columns         map[string]ColumnConfig `yaml:"columns,omitempty"           json:"columns,omitempty"`
}

type ColumnConfig struct {
	Type     string `yaml:"type,omitempty"     json:"type,omitempty"`
	Units    string `yaml:"units,omitempty"    json:"units,omitempty"`
	Tooltip  string `yaml:"tooltip,omitempty"  json:"tooltip,omitempty"`
	Visible  *bool  `yaml:"visible,omitempty"  json:"visible,omitempty"`
	Sortable *bool  `yaml:"sortable,omitempty" json:"sortable,omitempty"`
}

func (f *Config) derivedName() string {
	if f.Name != "" {
		return f.Name
	}
	return deriveNameFromID(f.ID)
}

func deriveNameFromID(id string) string {
	words := strings.Split(strings.ReplaceAll(id, "_", "-"), "-")
	for i, w := range words {
		if len(w) > 0 {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}

func (f *Config) Validate(idx int, seen map[string]bool) []error {
	var errs []error
	fidx := idx + 1

	if f.ID == "" {
		errs = append(errs, fmt.Errorf("functions[%d] missing id", fidx))
	}
	if f.Query == "" {
		errs = append(errs, fmt.Errorf("functions[%d] missing query", fidx))
	}

	if f.ID != "" {
		if strings.Contains(f.ID, ":") {
			errs = append(errs, fmt.Errorf("functions[%d] id %q cannot contain ':'", fidx, f.ID))
		}
		if _, dup := seen[f.ID]; dup {
			errs = append(errs, fmt.Errorf("functions[%d] duplicate id %q", fidx, f.ID))
		}
		seen[f.ID] = true
	}

	if f.Limit < 0 {
		errs = append(errs, fmt.Errorf("functions[%d] limit cannot be negative", fidx))
	}
	if f.Limit > maxFunctionLimit {
		errs = append(errs, fmt.Errorf("functions[%d] limit exceeds maximum (%d)", fidx, maxFunctionLimit))
	}
	if f.Timeout.Duration() < 0 {
		errs = append(errs, fmt.Errorf("functions[%d] timeout cannot be negative", fidx))
	}

	validTypes := map[string]bool{
		"string": true, "integer": true, "float": true,
		"boolean": true, "duration": true, "timestamp": true,
	}
	for colName, col := range f.Columns {
		if col.Type != "" && !validTypes[col.Type] {
			errs = append(errs, fmt.Errorf("functions[%d] column %q invalid type %q", fidx, colName, col.Type))
		}
	}

	return errs
}
