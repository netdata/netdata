// SPDX-License-Identifier: GPL-3.0-or-later

package uwsgi

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

var (
	workerStatuses          = []string{"idle", "busy", "cheap", "pause", "sig"}
	requestHandlingStatuses = []string{"accepting", "not_accepting"}
)

type metrics struct {
	meter metrix.SnapshotMeter

	workersTX         metrix.SnapshotCounter
	workersRequests   metrix.SnapshotCounter
	workersHarakiris  metrix.SnapshotCounter
	workersExceptions metrix.SnapshotCounter
	workersRespawns   metrix.SnapshotCounter

	workerTX                    metrix.SnapshotCounter
	workerRequests              metrix.SnapshotCounter
	workerDeltaRequests         metrix.SnapshotCounter
	workerAvgRequestTime        metrix.SnapshotGauge
	workerHarakiris             metrix.SnapshotCounter
	workerExceptions            metrix.SnapshotCounter
	workerStatus                metrix.StateSetInstrument
	workerRequestHandlingStatus metrix.StateSetInstrument
	workerRespawns              metrix.SnapshotCounter
	workerMemoryRSS             metrix.SnapshotGauge
	workerMemoryVSZ             metrix.SnapshotGauge
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	return metrics{
		meter: meter,

		workersTX:         meter.Counter("workers_tx"),
		workersRequests:   meter.Counter("workers_requests"),
		workersHarakiris:  meter.Counter("workers_harakiris"),
		workersExceptions: meter.Counter("workers_exceptions"),
		workersRespawns:   meter.Counter("workers_respawns"),

		workerTX:             meter.Counter("worker_tx"),
		workerRequests:       meter.Counter("worker_requests"),
		workerDeltaRequests:  meter.Counter("worker_delta_requests"),
		workerAvgRequestTime: meter.Gauge("worker_average_request_time"),
		workerHarakiris:      meter.Counter("worker_harakiris"),
		workerExceptions:     meter.Counter("worker_exceptions"),
		workerStatus:         meter.StateSet("worker_status", metrix.WithStateSetStates(workerStatuses...)),
		workerRequestHandlingStatus: meter.StateSet("worker_request_handling_status",
			metrix.WithStateSetStates(requestHandlingStatuses...)),
		workerRespawns:  meter.Counter("worker_respawns"),
		workerMemoryRSS: meter.Gauge("worker_memory_rss"),
		workerMemoryVSZ: meter.Gauge("worker_memory_vsz"),
	}
}
