// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"maps"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Only snapshot gauge fields can represent a missing reading on the first poll.
// Cumulative fields use the incremental algorithm in charts.yaml.
type metrics struct {
	spaceLabels map[string]tablespaceLabels
	meter       metrix.SnapshotMeter
	sysMetrics  metrix.SnapshotMeasureSetGauge
	sysStat     metrix.SnapshotMeasureSetGauge
	tablespace  metrix.SnapshotMeasureSetGauge
	waitClass   metrix.SnapshotMeasureSetGaugeVec
}

type tablespaceLabels struct {
	autoextend string
	set        metrix.LabelSet
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	return metrics{
		spaceLabels: make(map[string]tablespaceLabels),
		meter:       meter,
		sysMetrics:  meter.MeasureSetGauge("sysmetric", fields(slices.Sorted(maps.Values(sysMetricFields))...)),
		sysStat:     meter.MeasureSetGauge("sysstat", fields(slices.Sorted(maps.Values(sysStatFields))...)),
		tablespace:  meter.MeasureSetGauge("tablespace", fields("utilization", "avail", "used")),
		waitClass:   meter.Vec("wait_class").MeasureSetGauge("wait_class", fields("wait_time")),
	}
}

func fields(names ...string) metrix.InstrumentOption {
	specs := make([]metrix.MeasureFieldSpec, len(names))
	for i, name := range names {
		specs[i].Name = name
	}
	return metrix.WithMeasureSetFields(specs...)
}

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
}
