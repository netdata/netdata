// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"context"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Each configured query runs once. Its blocks consume the same row before the next Scan.
type preparedQuery struct {
	statement   string
	description string
	timing      metrix.SnapshotGauge
	blocks      []*metricBlock
}

// Duration measures QueryContext up to its return, excluding row iteration.
func (c *Collector) runSQL(ctx context.Context, q *preparedQuery, check bool) (int64, error) {
	qctx := ctx
	cancel := func() {}
	if d := c.Timeout.Duration(); d > 0 {
		qctx, cancel = context.WithTimeout(ctx, d)
	}
	defer cancel()

	start := time.Now()
	rows, err := c.db.QueryContext(qctx, q.statement)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()

	duration := time.Since(start).Milliseconds()

	columns, err := rows.Columns()
	if err != nil {
		return 0, err
	}

	scan := makeRawBytesSlice(len(columns))
	row := make(map[string]string, len(columns))

	for rows.Next() {
		if err := rows.Scan(scan...); err != nil {
			return 0, err
		}
		for i := range columns {
			row[columns[i]] = rawBytesToString(scan[i])
		}
		for _, block := range q.blocks {
			block.addRow(row, check)
		}
	}

	return duration, rows.Err()
}
