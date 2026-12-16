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

func (c *Collector) collectQuery(ctx context.Context, q *preparedQuery, check bool) error {
	groups := make([]map[string]*rowGroup, len(q.blocks))
	for i, block := range q.blocks {
		groups[i] = make(map[string]*rowGroup, len(block.previous))
		if !check {
			for key, labels := range block.detected {
				groups[i][key] = &rowGroup{
					labels: labels,
					fields: make([]fieldValue, len(block.dims)),
				}
			}
		}
	}

	duration, err := c.runSQL(ctx, q.statement, func(row map[string]string) {
		for i, block := range q.blocks {
			block.addRow(groups[i], row, check)
		}
	})
	if err != nil {
		return err
	}

	if check {
		// Preserve charts discovered by Check even if the first poll returns no rows.
		for i, block := range q.blocks {
			block.detected = make(map[string]metrix.LabelSet, len(groups[i]))
			for key, group := range groups[i] {
				block.detected[key] = group.labels
			}
		}
		return nil
	}

	q.timing.Observe(float64(duration))
	for i, block := range q.blocks {
		block.write(groups[i])
	}
	return nil
}

// Duration measures QueryContext up to its return, excluding row iteration.
func (c *Collector) runSQL(ctx context.Context, query string, consume func(map[string]string)) (int64, error) {
	qctx := ctx
	cancel := func() {}
	if d := c.Timeout.Duration(); d > 0 {
		qctx, cancel = context.WithTimeout(ctx, d)
	}
	defer cancel()

	start := time.Now()
	rows, err := c.db.QueryContext(qctx, query)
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
		consume(row)
	}

	return duration, rows.Err()
}
