// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

import (
	"context"
	"errors"
	"strconv"
)

const querySystemMetrics = `
SELECT
    metric,
    value 
FROM
    system.metrics FORMAT CSVWithNames
`

func (c *Collector) collectSystemMetrics(ctx context.Context, publish bool) error {
	found := false
	err := c.queryCSV(ctx, querySystemMetrics, []string{"metric", "value"}, func(row []string) {
		g, ok := c.metrics.gauges[row[0]]
		if !ok {
			return
		}
		found = true
		if !publish {
			return
		}
		if v, err := strconv.ParseInt(row[1], 10, 64); err == nil {
			g.Observe(float64(v))
		}
	})
	if err != nil {
		return err
	}
	if !found {
		return errors.New("no system metrics data returned")
	}
	return nil
}

var systemMetrics = []string{
	"Query",
	"TCPConnection",
	"HTTPConnection",
	"MySQLConnection",
	"PostgreSQLConnection",
	"InterserverConnection",
	"MemoryTracking",
	"QueryPreempted",
	"ReplicatedFetch",
	"ReplicatedSend",
	"ReplicatedChecks",
	"ReadonlyReplica",
	"PartsTemporary",
	"PartsPreActive",
	"PartsActive",
	"PartsDeleting",
	"PartsDeleteOnDestroy",
	"PartsOutdated",
	"PartsWide",
	"PartsCompact",
	"DistributedSend",
	"DistributedFilesToInsert",
}
