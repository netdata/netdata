// SPDX-License-Identifier: GPL-3.0-or-later

package couchdb

// https://docs.couchdb.org/en/stable/api/server/common.html
type cdbMetrics struct {
	NodeStats   *cdbNodeStats
	NodeSystem  *cdbNodeSystem
	ActiveTasks []cdbActiveTask
	DBStats     []cdbDBStats
}

type cdbActiveTask struct {
	Type string `json:"type"`
}

type cdbStat struct {
	Value float64 `json:"value"`
}

type cdbNodeStats struct {
	CouchDB struct {
		DatabaseReads  cdbStat `json:"database_reads"`
		DatabaseWrites cdbStat `json:"database_writes"`
		HTTPd          struct {
			ViewReads cdbStat `json:"view_reads"`
		} `json:"httpd"`
		HTTPdRequestMethods map[string]cdbStat `json:"httpd_request_methods"`
		HTTPdStatusCodes    map[string]cdbStat `json:"httpd_status_codes"`
		OpenOSFiles         cdbStat            `json:"open_os_files"`
	} `json:"couchdb"`
	CouchReplicator struct {
		Jobs struct {
			Running cdbStat `json:"running"`
			Pending cdbStat `json:"pending"`
			Crashed cdbStat `json:"crashed"`
		} `json:"jobs"`
	} `json:"couch_replicator"`
}

type cdbNodeSystem struct {
	Memory struct {
		Other     float64 `json:"other"`
		Atom      float64 `json:"atom"`
		Processes float64 `json:"processes"`
		Binary    float64 `json:"binary"`
		Code      float64 `json:"code"`
		Ets       float64 `json:"ets"`
	} `json:"memory"`
	Reductions              float64        `json:"reductions"`
	OSProcCount             float64        `json:"os_proc_count"`
	ProcessCount            float64        `json:"process_count"`
	InternalReplicationJobs float64        `json:"internal_replication_jobs"`
	MessageQueues           map[string]any `json:"message_queues"`
}

type cdbDBStats struct {
	Key   string    `json:"key"`
	Error string    `json:"error"`
	Info  cdbDBInfo `json:"info"`
}

type cdbDBInfo struct {
	Sizes struct {
		File     float64 `json:"file"`
		External float64 `json:"external"`
		Active   float64 `json:"active"`
	} `json:"sizes"`
	DocDelCount float64 `json:"doc_del_count"`
	DocCount    float64 `json:"doc_count"`
}
