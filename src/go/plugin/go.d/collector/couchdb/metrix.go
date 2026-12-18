// SPDX-License-Identifier: GPL-3.0-or-later

package couchdb

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

var (
	requestMethods = []string{"COPY", "DELETE", "GET", "HEAD", "OPTIONS", "POST", "PUT"}
	responseCodes  = []string{
		"200", "201", "202", "204", "206",
		"301", "302", "304",
		"400", "401", "403", "404", "406", "409", "412", "413", "414", "415", "416", "417",
		"500", "501", "503",
	}
)

// Snapshot measure sets can keep the dimensions of an unavailable endpoint from the first poll.
// The template applies the incremental algorithm to the cumulative readings.
type metrics struct {
	node     metrix.SnapshotMeasureSetGauge
	methods  metrix.SnapshotMeasureSetGauge
	codes    metrix.SnapshotMeasureSetGauge
	classes  metrix.SnapshotMeasureSetGauge
	system   metrix.SnapshotMeasureSetGauge
	tasks    metrix.SnapshotMeasureSetGauge
	database metrix.SnapshotMeasureSetGaugeVec
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	fields := func(names ...string) metrix.InstrumentOption {
		specs := make([]metrix.MeasureFieldSpec, len(names))
		for i, name := range names {
			specs[i].Name = name
		}
		return metrix.WithMeasureSetFields(specs...)
	}
	return metrics{
		node: meter.MeasureSetGauge("node", fields(
			"database_reads", "database_writes", "view_reads", "open_os_files",
			"jobs_running", "jobs_pending", "jobs_crashed",
		)),
		methods: meter.MeasureSetGauge("method", fields(requestMethods...)),
		codes:   meter.MeasureSetGauge("response", fields(responseCodes...)),
		classes: meter.MeasureSetGauge("class", fields("2xx", "3xx", "4xx", "5xx")),
		system: meter.MeasureSetGauge("system", fields(
			"memory_atom", "memory_binary", "memory_code", "memory_ets", "memory_processes", "memory_other",
			"os_proc_count", "process_count", "peak_msg_queue", "reductions", "internal_replication_jobs",
		)),
		tasks: meter.MeasureSetGauge(
			"tasks",
			fields("indexer", "database_compaction", "replication", "view_compaction"),
		),
		database: meter.Vec("database").MeasureSetGauge("db", fields(
			"sizes_file", "sizes_external", "sizes_active", "doc_count", "doc_del_count",
		)),
	}
}
