// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

// snapshot is what one poll read from the system tables.
type snapshot struct {
	// By the name in the table. They have only the values that charts use and the server reported.
	events       map[string]float64 // system.events
	metrics      map[string]float64 // system.metrics
	asyncMetrics map[string]float64 // system.asynchronous_metrics

	tables []tableSnapshot // system.parts
	disks  []diskSnapshot  // system.disks

	longestQuery float64 // system.processes, seconds
}

type tableID struct {
	database string
	name     string
}

// tableSnapshot sums up the active parts of one table.
type tableSnapshot struct {
	id    tableID
	bytes int64
	parts int64
	rows  int64
}

type diskSnapshot struct {
	name  string
	free  int64
	total int64
}
