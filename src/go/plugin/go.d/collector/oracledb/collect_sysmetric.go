// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// The CDB root and a non-CDB database report their system metrics in V$SYSMETRIC. Inside a pluggable database,
// V$SYSMETRIC has no rows (Oracle 21c and 23ai) and V$CON_SYSMETRIC, available from 12.2, holds the PDB's own metrics.
var (
	querySysMetrics    = sysMetricsQuery("v$sysmetric")
	queryConSysMetrics = sysMetricsQuery("v$con_sysmetric")
)

// sysMetricsQuery selects the latest values of the metrics in sysMetricFields from the 60-second group of view.
func sysMetricsQuery(view string) string {
	return fmt.Sprintf(`
SELECT
    METRIC_NAME,
    VALUE
FROM
    %[1]s
WHERE
    METRIC_NAME IN (
        'Session Count',
        'Session Limit %%',
        'Average Active Sessions',
        'Buffer Cache Hit Ratio',
        'Cursor Cache Hit Ratio',
        'Library Cache Hit Ratio',
        'Row Cache Hit Ratio',
        'Database Wait Time Ratio',
        'SQL Service Response Time'
    )
    AND
    intsize_csec
    = (SELECT max(intsize_csec) FROM %[1]s)
`, view)
}

const (
	queryVersion     = `SELECT version FROM v$instance`
	queryContainerID = `SELECT SYS_CONTEXT('USERENV', 'CON_ID') AS CON_ID FROM dual`
)

// sysMetricFields maps the metrics that querySysMetrics selects to their measure fields.
var sysMetricFields = map[string]string{
	"Session Count":             "sessions",
	"Session Limit %":           "session_limit",
	"Average Active Sessions":   "active_sessions",
	"Buffer Cache Hit Ratio":    "buffer_hit_ratio",
	"Cursor Cache Hit Ratio":    "cursor_hit_ratio",
	"Library Cache Hit Ratio":   "library_hit_ratio",
	"Row Cache Hit Ratio":       "row_hit_ratio",
	"Database Wait Time Ratio":  "wait_time_ratio",
	"SQL Service Response Time": "sql_response_time",
}

func (c *Collector) collectSysMetrics(ctx context.Context, s *snapshot) error {
	if c.sysMetricsQuery == "" {
		pdb, err := c.connectedToPDB(ctx)
		if err != nil {
			return err
		}
		c.sysMetricsQuery = querySysMetrics
		if pdb {
			c.sysMetricsQuery = queryConSysMetrics
		}
	}
	return c.forEachRow(ctx, c.sysMetricsQuery, func(r row) error {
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

// connectedToPDB reports whether the job's session is in a pluggable database of Oracle 12.2 or later. Container IDs
// are 0 for a non-CDB, 1 for the CDB root and higher for PDBs. Older versions have no V$CON_SYSMETRIC and are treated
// as non-CDB.
func (c *Collector) connectedToPDB(ctx context.Context) (bool, error) {
	var version string
	if err := c.forEachRow(ctx, queryVersion, func(r row) error {
		version = r["VERSION"]
		return nil
	}); err != nil {
		return false, fmt.Errorf("read version: %w", err)
	}
	if !hasConSysMetric(version) {
		return false, nil
	}
	var conID float64
	if err := c.forEachRow(ctx, queryContainerID, func(r row) error {
		v, err := r.number("CON_ID")
		conID = v
		return err
	}); err != nil {
		return false, fmt.Errorf("read container ID: %w", err)
	}
	return conID > 1, nil
}

// hasConSysMetric reports whether an Oracle version, as V$INSTANCE gives it ("19.0.0.0.0"), is 12.2 or later.
func hasConSysMetric(version string) bool {
	major, rest, _ := strings.Cut(version, ".")
	minor, _, _ := strings.Cut(rest, ".")
	ma, err := strconv.Atoi(major)
	if err != nil {
		return false
	}
	mi, err := strconv.Atoi(minor)
	if err != nil {
		return false
	}
	return ma > 12 || ma == 12 && mi >= 2
}
