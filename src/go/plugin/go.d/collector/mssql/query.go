// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// queryRow reads the only row of a query. A missing row is an error.
func (c *Collector) queryRow(ctx context.Context, query, name string, dest ...any) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	if err := c.db.QueryRowContext(ctx, query).Scan(dest...); err != nil {
		return fmt.Errorf("%s query failed: %w", name, err)
	}
	return nil
}

// queryRows calls read for every row of a query. A row that read rejects is skipped, so one
// unreadable value does not hide the others.
func (c *Collector) queryRows(
	ctx context.Context, query, name string, read func(*sql.Rows) error, args ...any,
) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("%s query failed: %w", name, err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		if err := read(rows); err != nil {
			c.Debugf("%s query: row skipped: %v", name, err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("%s query failed: %w", name, err)
	}
	return nil
}

// queryCounter reads a single performance counter.
func (c *Collector) queryCounter(ctx context.Context, query, name string) (int64, error) {
	var value int64
	err := c.queryRow(ctx, query, name, &value)
	return value, err
}

// queryCounters reads (counter, value) rows. Performance counter names are padded with spaces.
func (c *Collector) queryCounters(
	ctx context.Context, query, name string, observe func(counter string, value int64),
) error {
	return c.queryRows(ctx, query, name, func(rows *sql.Rows) error {
		var counter string
		var value int64
		if err := rows.Scan(&counter, &value); err != nil {
			return err
		}
		observe(strings.TrimSpace(counter), value)
		return nil
	})
}

// queryInstanceCounters reads (instance, counter, value) rows, where the instance is the
// database or lock resource type the counter belongs to.
func (c *Collector) queryInstanceCounters(
	ctx context.Context, query, name string, observe func(instance, counter string, value int64),
) error {
	return c.queryRows(ctx, query, name, func(rows *sql.Rows) error {
		var instance, counter string
		var value int64
		if err := rows.Scan(&instance, &counter, &value); err != nil {
			return err
		}
		observe(strings.TrimSpace(instance), strings.TrimSpace(counter), value)
		return nil
	})
}
