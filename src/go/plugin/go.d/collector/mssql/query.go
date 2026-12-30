// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"fmt"
)

// queryRow reads the only row of a query. A missing row is an error.
func (c *Collector) queryRow(ctx context.Context, query, name string, dest ...any) error {
	return c.query(ctx, name, func(ctx context.Context) error {
		return c.conn.QueryRowContext(ctx, query).Scan(dest...)
	})
}

// queryRows calls read for every row of a query. A row that read rejects is skipped, so one
// unreadable value does not hide the others.
func (c *Collector) queryRows(
	ctx context.Context, query, name string, read func(*sql.Rows) error, args ...any,
) error {
	return c.query(ctx, name, func(ctx context.Context) error {
		rows, err := c.conn.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			if err := read(rows); err != nil {
				c.Debugf("%s query: row skipped: %v", name, err)
			}
		}
		return rows.Err()
	})
}

// writeRows is queryRows for metrics. It runs the writes that read returns after the last row, so a result that breaks
// off publishes nothing.
func (c *Collector) writeRows(
	ctx context.Context, query, name string, read func(*sql.Rows) (write func(), err error),
) error {
	var writes []func()
	err := c.queryRows(ctx, query, name, func(rows *sql.Rows) error {
		write, err := read(rows)
		if err == nil && write != nil {
			writes = append(writes, write)
		}
		return err
	})
	if err != nil {
		return err
	}
	for _, write := range writes {
		write()
	}
	return nil
}

// query runs one query with its own timeout. After a timeout or a lost connection the cycle sends no more queries.
func (c *Collector) query(ctx context.Context, name string, run func(context.Context) error) error {
	if c.conn.lost != nil {
		return fmt.Errorf("%s query not sent: %w", name, errConnectionLost)
	}

	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()
	err := run(ctx)
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		c.conn.lost = fmt.Errorf("%s query failed: %w", name, err)
		return c.conn.lost
	case !c.conn.usable():
		c.conn.lost = fmt.Errorf("%s query failed: %w: %w", name, errConnectionLost, err)
		return c.conn.lost
	}
	return fmt.Errorf("%s query failed: %w", name, err)
}
