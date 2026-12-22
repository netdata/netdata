// SPDX-License-Identifier: GPL-3.0-or-later

package couchdb

// scrapeResult holds the responses of one poll. A nil field means that its request failed or was not sent.
type scrapeResult struct {
	stats  *nodeStats
	system *nodeSystem
	tasks  []activeTask
	dbs    []dbInfoResult
}

func (r *scrapeResult) empty() bool {
	return r.stats == nil && r.system == nil && r.tasks == nil && r.dbs == nil
}

// https://docs.couchdb.org/en/stable/api/server/common.html#node-node-name-stats
type nodeStats struct {
	CouchDB struct {
		DatabaseReads  stat `json:"database_reads"`
		DatabaseWrites stat `json:"database_writes"`
		HTTPd          struct {
			ViewReads stat `json:"view_reads"`
		} `json:"httpd"`
		HTTPdRequestMethods map[string]stat `json:"httpd_request_methods"`
		HTTPdStatusCodes    map[string]stat `json:"httpd_status_codes"`
		OpenOSFiles         stat            `json:"open_os_files"`
	} `json:"couchdb"`
	CouchReplicator struct {
		Jobs struct {
			Running stat `json:"running"`
			Pending stat `json:"pending"`
			Crashed stat `json:"crashed"`
		} `json:"jobs"`
	} `json:"couch_replicator"`
}

type stat struct {
	Value float64 `json:"value"`
}

// https://docs.couchdb.org/en/stable/api/server/common.html#node-node-name-system
type nodeSystem struct {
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

// https://docs.couchdb.org/en/stable/api/server/common.html#active-tasks
type activeTask struct {
	Node string `json:"node"`
	Type string `json:"type"`
}

// The answer of GET /_node/_local, CouchDB 3.0 and later.
type nodeInfo struct {
	Name string `json:"name"`
}

// One entry of the database info response: Info for an existing database, Error for a missing one.
// https://docs.couchdb.org/en/stable/api/server/common.html#dbs-info
type dbInfoResult struct {
	Key   string `json:"key"`
	Error string `json:"error"`
	Info  dbInfo `json:"info"`
}

type dbInfo struct {
	Sizes struct {
		File     float64 `json:"file"`
		External float64 `json:"external"`
		Active   float64 `json:"active"`
	} `json:"sizes"`
	DocDelCount float64 `json:"doc_del_count"`
	DocCount    float64 `json:"doc_count"`
}
