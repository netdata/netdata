// SPDX-License-Identifier: GPL-3.0-or-later

package couchdb

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *metrics) write(res *scrapeResult, databases []string) {
	m.writeNodeStats(res.stats)
	m.writeNodeSystem(res.system)
	m.writeActiveTasks(res.tasks)
	m.writeDatabases(res.dbs, databases)
}

// observe writes the fields, or marks all of them unavailable, so the charts get a gap instead of a zero.
func observe(gauge metrix.SnapshotMeasureSetGauge, available bool, fields map[string]metrix.SampleValue) {
	if !available {
		for name := range fields {
			fields[name] = math.NaN()
		}
	}
	gauge.ObserveFields(fields)
}

func (m *metrics) writeNodeStats(stats *nodeStats) {
	available := stats != nil
	if !available {
		stats = &nodeStats{}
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

func (m *metrics) writeNodeSystem(system *nodeSystem) {
	available := system != nil
	if !available {
		system = &nodeSystem{}
	}
	observe(m.system, available, map[string]metrix.SampleValue{
		"memory_atom":               system.Memory.Atom,
		"memory_binary":             system.Memory.Binary,
		"memory_code":               system.Memory.Code,
		"memory_ets":                system.Memory.Ets,
		"memory_processes":          system.Memory.Processes,
		"memory_other":              system.Memory.Other,
		"os_proc_count":             system.OSProcCount,
		"process_count":             system.ProcessCount,
		"peak_msg_queue":            peakMessageQueue(system.MessageQueues),
		"reductions":                system.Reductions,
		"internal_replication_jobs": system.InternalReplicationJobs,
	})
}

// peakMessageQueue returns the longest message queue. CouchDB reports a queue as a number, or as an object with a
// count for a group of processes.
func peakMessageQueue(queues map[string]any) float64 {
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

func (m *metrics) writeActiveTasks(tasks []activeTask) {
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

func (m *metrics) writeDatabases(dbs []dbInfoResult, databases []string) {
	infoByName := make(map[string]dbInfo, len(dbs))
	for _, db := range dbs {
		if db.Error == "" {
			infoByName[db.Key] = db.Info
		}
	}
	// Only configured names become dimensions, including when a key is missing or returns an error.
	for _, name := range databases {
		info, ok := infoByName[name]
		observe(m.database.WithLabelValues(name), ok, map[string]metrix.SampleValue{
			"sizes_file":     info.Sizes.File,
			"sizes_external": info.Sizes.External,
			"sizes_active":   info.Sizes.Active,
			"doc_count":      info.DocCount,
			"doc_del_count":  info.DocDelCount,
		})
	}
}
