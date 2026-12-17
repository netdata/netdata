// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

import (
	"context"
	"strconv"
)

const queryLongestQueryTime = `
SELECT
    toString(max(elapsed)) as value 
FROM
    system.processes FORMAT CSVWithNames
`

func (c *Collector) collectLongestRunningQueryTime(ctx context.Context, publish bool) error {
	return c.queryCSV(ctx, queryLongestQueryTime, []string{"value"}, func(row []string) {
		if !publish {
			return
		}
		if v, err := strconv.ParseFloat(row[0], 64); err == nil {
			c.metrics.longestQuery.Observe(float64(int64(v * precision)))
		}
	})
}
