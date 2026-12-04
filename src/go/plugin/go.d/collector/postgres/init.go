// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"errors"
	"math"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
)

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

func (c *Collector) initDBSelector() (matcher.Matcher, error) {
	if c.DBSelector == "" {
		return nil, nil
	}

	return matcher.NewSimplePatternsMatcher(c.DBSelector)
}
