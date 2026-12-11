// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"errors"
	"math"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
)

type Config struct {
	Name               string                 `yaml:"name,omitempty" json:"name,omitempty"`
	Vnode              string                 `yaml:"vnode,omitempty" json:"vnode"`
	UpdateEvery        int                    `yaml:"update_every,omitempty" json:"update_every"`
	AutoDetectionRetry int                    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	DSN                string                 `yaml:"dsn" json:"dsn"`
	Timeout            confopt.Duration       `yaml:"timeout,omitempty" json:"timeout"`
	CloudAuth          cloudauth.Config       `yaml:"cloud_auth" json:"cloud_auth"`
	DBSelector         string                 `yaml:"collect_databases_matching,omitempty" json:"collect_databases_matching"`
	XactTimeHistogram  histogramBounds        `yaml:"transaction_time_histogram,omitempty" json:"transaction_time_histogram"`
	QueryTimeHistogram histogramBounds        `yaml:"query_time_histogram,omitempty" json:"query_time_histogram"`
	MaxDBTables        int64                  `yaml:"max_db_tables" json:"max_db_tables"`
	MaxDBIndexes       int64                  `yaml:"max_db_indexes" json:"max_db_indexes"`
	MaxStatements      int64                  `yaml:"max_statements" json:"max_statements"`
	Functions          pgfunc.FunctionsConfig `yaml:"functions,omitempty" json:"functions"`
}

type histogramBounds []float64

// IsZero lets YAML omit an unspecified option while preserving an explicit empty list.
func (b histogramBounds) IsZero() bool { return b == nil }

func (c *Collector) validateConfig() error {
	if c.DSN == "" {
		return errors.New("DSN not set")
	}
	if c.MaxDBTables < 0 || c.MaxDBIndexes < 0 || c.MaxStatements < 0 {
		return errors.New("max_db_tables, max_db_indexes and max_statements must be non-negative")
	}
	nonFinite := func(b float64) bool { return math.IsNaN(b) || math.IsInf(b, 0) }
	if slices.ContainsFunc(c.XactTimeHistogram, nonFinite) {
		return errors.New("transaction_time_histogram bounds must be finite")
	}
	if slices.ContainsFunc(c.QueryTimeHistogram, nonFinite) {
		return errors.New("query_time_histogram bounds must be finite")
	}
	return nil
}
