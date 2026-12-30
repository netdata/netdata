// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"strings"
)

func (c *Collector) collectWaits(ctx context.Context) error {
	m := &c.metrics.wait
	return c.writeRows(ctx, queryWaitStats, "wait stats", func(rows *sql.Rows) (func(), error) {
		var waitType string
		var totalMS, resourceMS, signalMS, maxMS, tasks int64
		if err := rows.Scan(&waitType, &totalMS, &resourceMS, &signalMS, &maxMS, &tasks); err != nil {
			return nil, err
		}

		return func() {
			labels := c.metrics.waitTypeLabels(strings.TrimSpace(waitType))
			m.totalTime.ObserveTotal(float64(totalMS), labels)
			m.resourceTime.ObserveTotal(float64(resourceMS), labels)
			m.signalTime.ObserveTotal(float64(signalMS), labels)
			m.maxTime.Observe(float64(maxMS), labels)
			m.tasks.ObserveTotal(float64(tasks), labels)
		}, nil
	})
}
