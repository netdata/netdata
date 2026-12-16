// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/sql/sqlfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
)

func TestCollector_Init(t *testing.T) {
	functions := []sqlfunc.Config{{ID: "test", Query: "SELECT 1"}}
	firstDim := func(c *Config) *DimensionConfig { return &c.Metrics[0].Charts[0].Dims[0] }

	tests := map[string]struct {
		change  func(*Config)
		wantErr []string // one entry per reported problem
	}{
		"metrics": {
			change: func(*Config) {},
		},
		"metrics and functions": {
			change: func(c *Config) { c.Functions = functions },
		},
		"functions only": {
			change: func(c *Config) { c.Metrics, c.Functions, c.FunctionOnly = nil, functions, true },
		},
		"cloud auth for PostgreSQL": {
			change: func(c *Config) { c.CloudAuth = azureDefaultAuth() },
		},
		"a label column as dimension without an explicit mode": {
			change: func(c *Config) { c.Metrics[0].LabelsFromRow = []RowLabelConfig{{Source: "value", Name: "value"}} },
		},

		"no connection": {
			change:  func(c *Config) { c.Driver, c.DSN = "", "" },
			wantErr: []string{"driver required", "dsn required"},
		},
		"unsupported driver": {
			change:  func(c *Config) { c.Driver = "sqlite" },
			wantErr: []string{`unsupported driver "sqlite"`},
		},
		"cloud auth for an unsupported driver": {
			change:  func(c *Config) { c.Driver, c.CloudAuth = driverMySQL, azureDefaultAuth() },
			wantErr: []string{`cloud_auth.provider "azure_ad" is supported only for drivers pgx, sqlserver, azuresql`},
		},
		"incomplete cloud auth": {
			change: func(c *Config) {
				c.CloudAuth = azureDefaultAuth()
				c.CloudAuth.AzureAD.Mode = cloudauth.AzureADAuthModeServicePrincipal
			},
			wantErr: []string{"mode_service_principal"},
		},
		"nothing to collect": {
			change:  func(c *Config) { c.Metrics = nil },
			wantErr: []string{"metrics required (or set function_only: true)"},
		},
		"functions only, without functions and with metrics": {
			change: func(c *Config) { c.FunctionOnly = true },
			wantErr: []string{
				"function_only is set but metrics are defined",
				"function_only is set but no functions defined",
			},
		},
		"invalid reusable queries": {
			change: func(c *Config) {
				c.Queries = []QueryConfig{{ID: "a", Query: "SELECT 1"}, {}, {ID: "a", Query: "SELECT 2"}}
			},
			wantErr: []string{"queries[2] missing id", "queries[2] missing query", `queries[3] duplicate id "a"`},
		},
		"invalid functions": {
			change:  func(c *Config) { c.Functions = []sqlfunc.Config{functions[0], functions[0], {ID: "other"}} },
			wantErr: []string{`functions[2] duplicate id "test"`, "functions[3] missing query"},
		},
		"empty metric block": {
			change: func(c *Config) { c.Metrics = append(c.Metrics, MetricBlockConfig{}) },
			wantErr: []string{
				"metrics[2] missing id",
				"metrics[2] must set exactly one of query_ref or query",
				"metrics[2] missing charts",
			},
		},
		"both query and query_ref": {
			change: func(c *Config) {
				c.Queries = []QueryConfig{{ID: "a", Query: "SELECT 1"}}
				c.Metrics[0].QueryRef = "a"
			},
			wantErr: []string{"metrics[1] must set exactly one of query_ref or query, not both"},
		},
		"unknown query_ref": {
			change:  func(c *Config) { c.Metrics[0].Query, c.Metrics[0].QueryRef = "", "a" },
			wantErr: []string{`metrics[1] query_ref "a" not found in queries`},
		},
		"unknown mode": {
			change:  func(c *Config) { c.Metrics[0].Mode = "rows" },
			wantErr: []string{`metrics[1] invalid mode "rows" (expected: columns|kv)`},
		},
		"kv without kv_mode": {
			change:  func(c *Config) { c.Metrics[0].Mode = "kv" },
			wantErr: []string{"metrics[1] kv mode requires kv_mode to be defined"},
		},
		"kv without a value column": {
			change: func(c *Config) {
				c.Metrics[0].Mode, c.Metrics[0].KVMode = "kv", &KVModeConfig{
					NameCol: "state",
				}
			},
			wantErr: []string{"metrics[1] kv_mode.value_col is required in kv mode"},
		},
		"kv with one column for both": {
			change: func(c *Config) {
				c.Metrics[0].Mode, c.Metrics[0].KVMode = "kv", &KVModeConfig{
					NameCol:  "state",
					ValueCol: "State",
				}
			},
			wantErr: []string{"metrics[1] kv_mode.name_col must differ from kv_mode.value_col"},
		},
		"kv dimension that reads the value column": {
			change: func(c *Config) {
				c.Metrics[0].Mode, c.Metrics[0].KVMode = "kv", &KVModeConfig{
					NameCol:  "state",
					ValueCol: "Value",
				}
			},
			wantErr: []string{`metrics[1].charts[1].dims[1] source "value" equals kv_mode.value_col`},
		},
		"a label column as dimension in columns mode": {
			change: func(c *Config) {
				c.Metrics[0].Mode = "columns"
				c.Metrics[0].LabelsFromRow = []RowLabelConfig{{Source: "Value", Name: "value"}}
			},
			wantErr: []string{`metrics[1].charts[1].dims[1] source "value" conflicts with labels_from_row source`},
		},
		"empty row label": {
			change: func(c *Config) { c.Metrics[0].LabelsFromRow = []RowLabelConfig{{}} },
			wantErr: []string{
				"metrics[1].labels_from_row[1] missing source",
				"metrics[1].labels_from_row[1] missing name",
			},
		},
		"empty chart": {
			change: func(c *Config) {
				c.Metrics[0].Charts = append(c.Metrics[0].Charts, ChartConfig{
					Title: " ",
				})
			},
			wantErr: []string{
				"metrics[1].charts[2] missing context",
				"metrics[1].charts[2] missing title",
				"metrics[1].charts[2] missing family",
				"metrics[1].charts[2] missing units",
				"metrics[1].charts[2] missing dims",
			},
		},
		"invalid dimensions": {
			change: func(c *Config) {
				dims := &c.Metrics[0].Charts[0].Dims
				*dims = append(*dims, DimensionConfig{}, DimensionConfig{
					Name:   "VALUE",
					Source: "other",
				})
			},
			wantErr: []string{
				"metrics[1].charts[1].dims[2] missing name",
				"metrics[1].charts[1].dims[2] missing source",
				`metrics[1].charts[1] duplicate dim name "VALUE"`,
			},
		},
		"status_when without a condition": {
			change:  func(c *Config) { firstDim(c).StatusWhen = &StatusWhenConfig{} },
			wantErr: []string{"metrics[1].charts[1].dims[1].status_when must set exactly one of equals, in or match"},
		},
		"status_when with two conditions": {
			change: func(c *Config) {
				firstDim(c).StatusWhen = &StatusWhenConfig{
					Equals: "a",
					Match:  "b",
				}
			},
			wantErr: []string{"metrics[1].charts[1].dims[1].status_when must set exactly one of equals, in or match"},
		},
		"status_when with an invalid expression": {
			change: func(c *Config) {
				firstDim(c).StatusWhen = &StatusWhenConfig{
					Match: "(",
				}
			},
			wantErr: []string{"metrics[1].charts[1].dims[1].status_when.match: error parsing regexp"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Driver = driverPostgres
			c.DSN = "postgres://netdata@localhost/db"
			c.Metrics = []MetricBlockConfig{{
				ID:     "test",
				Query:  "SELECT 1 AS value",
				Charts: []ChartConfig{testChart("test", "value")},
			}}
			tc.change(&c.Config)

			err := c.Init(t.Context())
			defer c.Cleanup(t.Context())

			if len(tc.wantErr) == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			problems := strings.Split(err.Error(), "\n")
			require.Len(t, problems, len(tc.wantErr), err.Error())
			for i, want := range tc.wantErr {
				assert.Contains(t, problems[i], want)
			}
		})
	}
}
