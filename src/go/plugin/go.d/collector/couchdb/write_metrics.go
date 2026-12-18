// SPDX-License-Identifier: GPL-3.0-or-later

package couchdb

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *metrics) write(ms *cdbMetrics, databases []string) {
	m.writeNodeStats(ms.NodeStats)
	m.writeSystemStats(ms.NodeSystem)
	m.writeActiveTasks(ms.ActiveTasks)
	m.writeDatabases(ms.DBStats, databases)
}

func observe(gauge metrix.SnapshotMeasureSetGauge, available bool, fields map[string]metrix.SampleValue) {
	if !available {
		for name := range fields {
			fields[name] = math.NaN()
		}
	}
	gauge.ObserveFields(fields)
}

func (m *metrics) writeNodeStats(stats *cdbNodeStats) {
	available := stats != nil
	if !available {
		stats = &cdbNodeStats{}
	}

	node := stats.CouchDB
	jobs := stats.CouchReplicator.Jobs
	observe(m.node, available, map[string]metrix.SampleValue{
		"database_reads":  node.DatabaseReads.Value,
		"database_writes": node.DatabaseWrites.Value,
		"view_reads":      node.HTTPd.ViewReads.Value,
		"open_os_files":   node.OpenOSFiles.Value,
		"jobs_running":    jobs.Running.Value,
		"jobs_pending":    jobs.Pending.Value,
		"jobs_crashed":    jobs.Crashed.Value,
	})

	methods := make(map[string]metrix.SampleValue, len(requestMethods))
	for _, method := range requestMethods {
		methods[method] = node.HTTPdRequestMethods[method].Value
	}
	observe(m.methods, available, methods)

	// CouchDB's 405 count contributes to the client error total but has no individual dimension.
	codes := make(map[string]metrix.SampleValue, len(responseCodes))
	classes := map[string]metrix.SampleValue{"4xx": node.HTTPdStatusCodes["405"].Value}
	for _, code := range responseCodes {
		value := node.HTTPdStatusCodes[code].Value
		codes[code] = value
		classes[code[:1]+"xx"] += value
	}
	observe(m.codes, available, codes)
	observe(m.classes, available, classes)
}

func (m *metrics) writeSystemStats(stats *cdbNodeSystem) {
	available := stats != nil
	if !available {
		stats = &cdbNodeSystem{}
	}
	observe(m.system, available, map[string]metrix.SampleValue{
		"memory_atom":               stats.Memory.Atom,
		"memory_binary":             stats.Memory.Binary,
		"memory_code":               stats.Memory.Code,
		"memory_ets":                stats.Memory.Ets,
		"memory_processes":          stats.Memory.Processes,
		"memory_other":              stats.Memory.Other,
		"os_proc_count":             stats.OSProcCount,
		"process_count":             stats.ProcessCount,
		"peak_msg_queue":            findMaxMQSize(stats.MessageQueues),
		"reductions":                stats.Reductions,
		"internal_replication_jobs": stats.InternalReplicationJobs,
	})
}

func findMaxMQSize(queues map[string]any) float64 {
	var peak float64
	for _, queue := range queues {
		switch v := queue.(type) {
		case float64:
			peak = math.Max(peak, v)
		case map[string]any:
			if count, ok := v["count"].(float64); ok {
				peak = math.Max(peak, count)
			}
		}
	}
	return peak
}

func (m *metrics) writeActiveTasks(tasks []cdbActiveTask) {
	counts := map[string]metrix.SampleValue{
		"indexer":             0,
		"database_compaction": 0,
		"replication":         0,
		"view_compaction":     0,
	}
	for _, task := range tasks {
		if _, ok := counts[task.Type]; ok {
			counts[task.Type]++
		}
	}
	observe(m.tasks, tasks != nil, counts)
}

func (m *metrics) writeDatabases(stats []cdbDBStats, databases []string) {
	byName := make(map[string]cdbDBInfo, len(stats))
	for _, db := range stats {
		if db.Error == "" {
			byName[db.Key] = db.Info
		}
	}
	// Only configured names become dimensions, including when a key is missing or returns an error.
	for _, name := range databases {
		db, ok := byName[name]
		observe(m.database.WithLabelValues(name), ok, map[string]metrix.SampleValue{
			"sizes_file":     db.Sizes.File,
			"sizes_external": db.Sizes.External,
			"sizes_active":   db.Sizes.Active,
			"doc_count":      db.DocCount,
			"doc_del_count":  db.DocDelCount,
		})
	}
}
