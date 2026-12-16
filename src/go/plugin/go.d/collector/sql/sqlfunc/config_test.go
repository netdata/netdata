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
			wantErr: []string{`functions[2] id "a:b" cannot contain ':'`},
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
