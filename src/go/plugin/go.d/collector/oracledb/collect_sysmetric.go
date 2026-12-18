// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"context"
	"fmt"
	"math"
)

const querySysMetrics = `
SELECT
    METRIC_NAME,
    VALUE
FROM
    v$sysmetric
WHERE
    METRIC_NAME IN (
        'Session Count',
        'Session Limit %',
        'Average Active Sessions',
        'Buffer Cache Hit Ratio',
        'Cursor Cache Hit Ratio',
        'Library Cache Hit Ratio',
        'Row Cache Hit Ratio',
        'Global Cache Blocks Corrupted',
        'Global Cache Blocks Lost',
        'Database Wait Time Ratio',
        'SQL Service Response Time'
    )
    AND
    intsize_csec
    = (SELECT max(intsize_csec) FROM sys.v_$sysmetric)
`

// sysMetricFields maps the metrics that querySysMetrics selects to their measure fields.
var sysMetricFields = map[string]string{
	"Session Count":                 "sessions",
	"Session Limit %":               "session_limit",
	"Average Active Sessions":       "active_sessions",
	"Buffer Cache Hit Ratio":        "buffer_hit_ratio",
	"Cursor Cache Hit Ratio":        "cursor_hit_ratio",
	"Library Cache Hit Ratio":       "library_hit_ratio",
	"Row Cache Hit Ratio":           "row_hit_ratio",
	"Global Cache Blocks Corrupted": "blocks_corrupted",
	"Global Cache Blocks Lost":      "blocks_lost",
	"Database Wait Time Ratio":      "wait_time_ratio",
	"SQL Service Response Time":     "sql_response_time",
}

func (c *Collector) collectSysMetrics(ctx context.Context, s *snapshot) error {
	return c.forEachRow(ctx, querySysMetrics, func(r row) error {
		name := r["METRIC_NAME"]
		value, err := r.number("VALUE")
		if err != nil {
			return fmt.Errorf("metric %q: %w", name, err)
		}
		if field, ok := sysMetricFields[name]; ok {
			s.sysMetrics[field] = math.Trunc(value * precision)
		}
		return nil
	})
}
