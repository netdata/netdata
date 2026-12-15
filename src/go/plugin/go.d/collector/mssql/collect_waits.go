// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"strings"
)

func (c *Collector) collectWaits(ctx context.Context) error {
	m := &c.metrics.wait
	return c.queryRows(ctx, queryWaitStats, "wait stats", func(rows *sql.Rows) error {
		var waitType string
		var totalMS, resourceMS, signalMS, maxMS, tasks int64
		if err := rows.Scan(&waitType, &totalMS, &resourceMS, &signalMS, &maxMS, &tasks); err != nil {
			return err
		}

		labels := c.metrics.waitTypeLabels(strings.TrimSpace(waitType))
		m.totalTime.ObserveTotal(float64(totalMS), labels)
		m.resourceTime.ObserveTotal(float64(resourceMS), labels)
		m.signalTime.ObserveTotal(float64(signalMS), labels)
		m.maxTime.Observe(float64(maxMS), labels)
		m.tasks.ObserveTotal(float64(tasks), labels)
		return nil
	})
}
