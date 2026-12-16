// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"context"
	"database/sql"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// query is one configured statement. It runs once per cycle, however many metric blocks
// read its rows.
type query struct {
	title     string // names the query in errors
	statement string
	blocks    []*metricBlock

	elapsed  time.Duration // until the server returned the result, without reading its rows
	duration metrix.SnapshotGauge
}

func (c *Collector) readQuery(ctx context.Context, q *query) error {
	ctx, cancel := withTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	start := time.Now()
	rows, err := c.db.QueryContext(ctx, q.statement)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	q.elapsed = time.Since(start)

	columns, err := rows.Columns()
	if err != nil {
		return err
	}

	values := make([]sql.RawBytes, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}

	row := make(map[string]string, len(columns))
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		for i, column := range columns {
			row[column] = string(values[i])
		}
		for _, block := range q.blocks {
			block.addRow(row)
		}
	}
	return rows.Err()
}

// withTimeout applies the configured timeout. Zero or less means no limit.
func withTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}
