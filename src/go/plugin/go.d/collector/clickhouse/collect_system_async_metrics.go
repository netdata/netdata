// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

import (
	"context"
	"errors"
	"strconv"
)

const querySystemAsyncMetrics = `
SELECT
    metric,
    value 
FROM
    system.asynchronous_metrics 
where
    metric LIKE 'Uptime' 
    OR metric LIKE 'MaxPartCountForPartition' 
    OR metric LIKE 'ReplicasMaxAbsoluteDelay' FORMAT CSVWithNames
`

func (c *Collector) collectSystemAsyncMetrics(ctx context.Context, publish bool) error {
	found := false
	err := c.queryCSV(ctx, querySystemAsyncMetrics, []string{"metric", "value"}, func(row []string) {
		g, ok := c.metrics.asyncMetrics[row[0]]
		if !ok {
			return
		}
		found = true
		if !publish {
			return
		}
		v, err := strconv.ParseFloat(row[1], 64)
		if err != nil {
			return
		}
		if row[0] == "ReplicasMaxAbsoluteDelay" {
			v *= precision
		}
		g.Observe(float64(int64(v)))
	})
	if err != nil {
		return err
	}
	if !found {
		return errors.New("no system async metrics data returned")
	}
	return nil
}
