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
        'user rollbacks',
        'gc blocks corrupt',
        'gc blocks lost'
    )
`

// sysStatFields maps the statistics that querySysStat selects to their measure fields.
var sysStatFields = map[string]string{
	"enqueue timeouts":           "enqueue_timeouts",
	"table scans (long tables)":  "long_scans",
	"table scans (short tables)": "short_scans",
	"sorts (disk)":               "disk_sorts",
	"sorts (memory)":             "memory_sorts",
	"physical write bytes":       "write_bytes",
	"physical read bytes":        "read_bytes",
	"physical writes":            "writes",
	"physical reads":             "reads",
	"logons cumulative":          "logons",
	"logons current":             "current_logons",
	"parse count (total)":        "parses",
	"execute count":              "executes",
	"user commits":               "commits",
	"user rollbacks":             "rollbacks",
	"gc blocks corrupt":          "gc_blocks_corrupted",
	"gc blocks lost":             "gc_blocks_lost",
}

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
