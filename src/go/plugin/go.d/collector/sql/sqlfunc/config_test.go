// SPDX-License-Identifier: GPL-3.0-or-later

package sqlfunc

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

func TestConfig_Validate(t *testing.T) {
	const invalidID = " cannot contain spaces, colons, double quotes or backslashes"
	allTypes := make(map[string]ColumnConfig)
	for name := range columnTypes {
		allTypes[name] = ColumnConfig{
			Type: name,
		}
	}

	tests := map[string]struct {
		config  Config
		wantErr []string // one entry per reported problem
	}{
		"minimal": {
			config: Config{
				ID:    "test",
				Query: "SELECT 1",
			},
		},
		"largest limit and every column type": {
			config: Config{
				ID:      "test",
				Query:   "SELECT 1",
				Limit:   maxLimit,
				Columns: allTypes,
			},
		},
		"empty": {
			wantErr: []string{"functions[2] missing id", "functions[2] missing query"},
		},
		"separator in the id": {
			config: Config{
				ID:    "a:b",
				Query: "SELECT 1",
			},
			wantErr: []string{`functions[2] id "a:b"` + invalidID},
		},
		"space in the id": {
			config: Config{
				ID:    "slow queries",
				Query: "SELECT 1",
			},
			wantErr: []string{`functions[2] id "slow queries"` + invalidID},
		},
		"quote in the id": {
			config: Config{
				ID:    `a"b`,
				Query: "SELECT 1",
			},
			wantErr: []string{`functions[2] id "a\"b"` + invalidID},
		},
		"backslash in the id": {
			config: Config{
				ID:    `a\b`,
				Query: "SELECT 1",
			},
			wantErr: []string{`functions[2] id "a\\b"` + invalidID},
		},
		"control character in the id": {
			config: Config{
				ID:    "a\x7fb",
				Query: "SELECT 1",
			},
			wantErr: []string{`functions[2] id "a\x7fb"` + invalidID},
		},
		"letters of other languages in the id": {
			config: Config{
				ID:    "запросы",
				Query: "SELECT 1",
			},
		},
		"negative limit and timeout": {
			config: Config{
				ID:      "test",
				Query:   "SELECT 1",
				Limit:   -1,
				Timeout: confopt.Duration(-time.Second),
			},
			wantErr: []string{"functions[2] limit cannot be negative", "functions[2] timeout cannot be negative"},
		},
		"limit above the maximum": {
			config: Config{
				ID:    "test",
				Query: "SELECT 1",
				Limit: maxLimit + 1,
			},
			wantErr: []string{"functions[2] limit exceeds maximum (10000)"},
		},
		"unknown column type": {
			config: Config{
				ID:      "test",
				Query:   "SELECT 1",
				Columns: map[string]ColumnConfig{"a": {Type: "Integer"}},
			},
			wantErr: []string{`functions[2] column "a" invalid type "Integer"`},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			err := tc.config.Validate("functions[2]")

			if len(tc.wantErr) == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, tc.wantErr, strings.Split(err.Error(), "\n"))
		})
	}
}

func TestConfig_displayName(t *testing.T) {
	tests := map[string]struct {
		config Config
		want   string
	}{
		"configured": {config: Config{
			ID:   "slow-queries",
			Name: "My queries",
		}, want: "My queries"},
		"from a dashed id": {config: Config{
			ID: "slow-queries",
		}, want: "Slow Queries"},
		"from an underscored": {config: Config{
			ID: "top__connections_",
		}, want: "Top  Connections "},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.config.displayName())
		})
	}
}

func TestConfig_help(t *testing.T) {
	tests := map[string]struct {
		description string
		want        string
	}{
		"plain":                      {description: "Slow queries, by time.", want: "Slow queries, by time."},
		"missing":                    {want: "Execute SQL query: test"},
		"blank":                      {description: " \n", want: "Execute SQL query: test"},
		"several lines":              {description: "Slow queries.\n\nBy\ttime.\n", want: "Slow queries. By time."},
		"quotes and backslashes":     {description: `The "top" of C:\data`, want: "The 'top' of C:/data"},
		"other control characters":   {description: "a\x00b\x7fc", want: "a b c"},
		"letters of other languages": {description: "Медленные запросы", want: "Медленные запросы"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			config := Config{
				ID:          "test",
				Description: tc.description,
			}
			assert.Equal(t, tc.want, config.help())
		})
	}
}
