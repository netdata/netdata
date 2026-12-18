// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"context"
	"fmt"
	"strconv"
)

const querySysStat = `
SELECT
    name,
    value
FROM
    v$sysstat
WHERE
    name IN (
        'enqueue timeouts',
        'table scans (long tables)',
        'table scans (short tables)',
        'sorts (disk)',
        'sorts (memory)',
        'physical write bytes',
        'physical read bytes',
        'physical writes',
        'physical reads',
        'logons cumulative',
        'logons current',
        'parse count (total)',
        'execute count',
        'user commits',
        'user rollbacks'
    )
`

func (c *Collector) collectSysStat(ctx context.Context, s *snapshot) error {
	return c.forEachRow(ctx, querySysStat, func(r row) error {
		name := r["NAME"]
		value, err := strconv.ParseInt(r["VALUE"], 10, 64)
		if err != nil {
			return fmt.Errorf("activity %q: %w", name, err)
		}
		if field, ok := sysStatFields[name]; ok {
			s.sysStat[field] = float64(value)
		}
		return nil
	})
}
