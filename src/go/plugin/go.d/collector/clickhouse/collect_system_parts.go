// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

import (
	"context"
	"strconv"
)

const querySystemParts = `
SELECT
    database,
    table,
    sum(bytes) as bytes,
    count() as parts,
    sum(rows) as rows 
FROM
    system.parts 
WHERE
    active = 1 
GROUP BY
    database,
    table FORMAT CSVWithNames
`

func (c *Collector) collectSystemParts(ctx context.Context, publish bool) error {
	// Keep bound gauges only for the latest inventory. The label set and three
	// series keys per table would otherwise be allocated on every poll.
	var tables map[tableID]tableMetrics
	if publish {
		tables = make(map[tableID]tableMetrics, len(c.metrics.tables))
	}
	err := c.queryCSV(ctx, querySystemParts, []string{"database", "table", "bytes", "parts", "rows"}, func(row []string) {
		if !publish {
			return
		}
		id := tableID{database: row[0], table: row[1]}
		table := c.metrics.table(id)
		tables[id] = table
		size, _ := strconv.ParseInt(row[2], 10, 64)
		parts, _ := strconv.ParseInt(row[3], 10, 64)
		rows, _ := strconv.ParseInt(row[4], 10, 64)
		table.size.Observe(float64(size))
		table.parts.Observe(float64(parts))
		table.rows.Observe(float64(rows))
	})
	if err == nil && publish {
		c.metrics.tables = tables
	}
	return err
}
