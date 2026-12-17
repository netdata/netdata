// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

import (
	"context"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

const querySystemDisks = `
SELECT
    name,
    sum(free_space) as free_space,
    sum(total_space) as total_space 
FROM
    system.disks 
GROUP BY
    name FORMAT CSVWithNames
`

func (c *Collector) collectSystemDisks(ctx context.Context, publish bool) error {
	return c.queryCSV(ctx, querySystemDisks, []string{"name", "free_space", "total_space"}, func(row []string) {
		if !publish {
			return
		}
		labels := c.metrics.meter.LabelSet(metrix.Label{Key: "disk_name", Value: row[0]})
		free, _ := strconv.ParseInt(row[1], 10, 64)
		total, _ := strconv.ParseInt(row[2], 10, 64)
		c.metrics.diskFree.Observe(float64(free), labels)
		c.metrics.diskUsed.Observe(float64(total-free), labels)
	})
}
