// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"context"
	"fmt"
	"math"
	"strconv"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlquery"
)

// row maps the column names of a result row to their values.
type row map[string]string

// number parses a finite numeric column.
func (r row) number(column string) (float64, error) {
	v, err := strconv.ParseFloat(r[column], 64)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", column, err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("non-finite %s", column)
	}
	return v, nil
}

// forEachRow runs a query with the job timeout and passes each result row to handle, stopping at its first error.
// The row is reused: handle must not keep it.
func (c *Collector) forEachRow(ctx context.Context, query string, handle func(row) error) error {
	c.Debugf("executing query: %s", query)
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	var handleErr error
	r := make(row)
	_, err := sqlquery.QueryRows(ctx, c.db, query, func(column, value string, rowEnd bool) {
		if handleErr != nil {
			return
		}
		r[column] = value
		if rowEnd {
			handleErr = handle(r)
		}
	})
	if err != nil {
		return err
	}
	return handleErr
}

func (c *Collector) ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()
	if err := c.db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping Oracle: %w", err)
	}
	return nil
}
