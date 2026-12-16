// SPDX-License-Identifier: GPL-3.0-or-later

package sqlfunc

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

const (
	defaultLimit = 100
	maxLimit     = 10000
)

// Config defines one Function: a query whose result is shown as a table.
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

// ColumnConfig overrides how one result column is shown.
type ColumnConfig struct {
	Type     string `yaml:"type,omitempty"     json:"type,omitempty"`
	Units    string `yaml:"units,omitempty"    json:"units,omitempty"`
	Tooltip  string `yaml:"tooltip,omitempty"  json:"tooltip,omitempty"`
	Visible  *bool  `yaml:"visible,omitempty"  json:"visible,omitempty"`
	Sortable *bool  `yaml:"sortable,omitempty" json:"sortable,omitempty"`
}

// Validate reports all problems of the Function. The at argument locates it in the job
// configuration, for example "functions[1]".
func (c Config) Validate(at string) error {
	var errs []error

	if c.ID == "" {
		errs = append(errs, fmt.Errorf("%s missing id", at))
	}
	if strings.ContainsFunc(c.ID, isInvalidInID) {
		errs = append(
			errs,
			fmt.Errorf("%s id %q cannot contain spaces, colons, double quotes or backslashes", at, c.ID),
		)
	}
	if c.Query == "" {
		errs = append(errs, fmt.Errorf("%s missing query", at))
	}
	if c.Limit < 0 {
		errs = append(errs, fmt.Errorf("%s limit cannot be negative", at))
	}
	if c.Limit > maxLimit {
		errs = append(errs, fmt.Errorf("%s limit exceeds maximum (%d)", at, maxLimit))
	}
	if c.Timeout < 0 {
		errs = append(errs, fmt.Errorf("%s timeout cannot be negative", at))
	}
	for name, column := range c.Columns {
		if _, ok := columnTypes[column.Type]; !ok && column.Type != "" {
			errs = append(errs, fmt.Errorf("%s column %q invalid type %q", at, name, column.Type))
		}
	}

	return errors.Join(errs...)
}

// isInvalidInID reports the characters that a public Function name cannot have, and the one
// that separates the ID from the job name.
func isInvalidInID(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune(`"\`+methodIDSeparator, r)
}

func (c Config) displayName() string {
	if c.Name != "" {
		return c.Name
	}
	return nameFromID(c.ID)
}

// help returns the description on one line. The plugin protocol sends it in double quotes and
// cannot escape characters.
func (c Config) help() string {
	text := strings.Map(func(r rune) rune {
		switch {
		case r == '"':
			return '\''
		case r == '\\':
			return '/'
		case unicode.IsControl(r):
			return ' '
		}
		return r
	}, c.Description)
	if text = strings.Join(strings.Fields(text), " "); text != "" {
		return text
	}
	return "Execute SQL query: " + c.ID
}

func (c Config) limit() int {
	if c.Limit == 0 {
		return defaultLimit
	}
	return c.Limit
}

func (c Config) timeout(jobTimeout time.Duration) time.Duration {
	if c.Timeout == 0 {
		return jobTimeout
	}
	return c.Timeout.Duration()
}

func (c Config) sortsDescending() bool {
	return c.DefaultSortDesc == nil || *c.DefaultSortDesc
}

// nameFromID turns "slow-queries" or "slow_queries" into "Slow Queries".
func nameFromID(id string) string {
	words := strings.Split(strings.ReplaceAll(id, "_", "-"), "-")
	for i, word := range words {
		if word != "" {
			words[i] = strings.ToUpper(word[:1]) + word[1:]
		}
	}
	return strings.Join(words, " ")
}
