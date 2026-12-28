// SPDX-License-Identifier: GPL-3.0-or-later

package uwsgi

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

var (
	workerStatuses          = []string{"idle", "busy", "cheap", "pause", "sig"}
	requestHandlingStatuses = []string{"accepting", "not_accepting"}
)

// serverMetrics are the totals of all workers.
type serverMetrics struct {
	tx         metrix.SnapshotCounter
	requests   metrix.SnapshotCounter
	harakiris  metrix.SnapshotCounter
	exceptions metrix.SnapshotCounter
	respawns   metrix.SnapshotCounter
}

func newServerMetrics(meter metrix.SnapshotMeter) serverMetrics {
	return serverMetrics{
		tx:         meter.Counter("workers_tx"),
		requests:   meter.Counter("workers_requests"),
		harakiris:  meter.Counter("workers_harakiris"),
		exceptions: meter.Counter("workers_exceptions"),
		respawns:   meter.Counter("workers_respawns"),
	}
}

type workerMetrics struct {
	meter metrix.SnapshotMeter

	tx                    metrix.SnapshotCounter
	requests              metrix.SnapshotCounter
	deltaRequests         metrix.SnapshotCounter
	averageRequestTime    metrix.SnapshotGauge
	harakiris             metrix.SnapshotCounter
	exceptions            metrix.SnapshotCounter
	status                metrix.StateSetInstrument
	requestHandlingStatus metrix.StateSetInstrument
	respawns              metrix.SnapshotCounter
	memoryRSS             metrix.SnapshotGauge
	memoryVSZ             metrix.SnapshotGauge
}

func newWorkerMetrics(meter metrix.SnapshotMeter) workerMetrics {
	return workerMetrics{
		meter: meter,

		tx:                 meter.Counter("worker_tx"),
		requests:           meter.Counter("worker_requests"),
		deltaRequests:      meter.Counter("worker_delta_requests"),
		averageRequestTime: meter.Gauge("worker_average_request_time"),
		harakiris:          meter.Counter("worker_harakiris"),
		exceptions:         meter.Counter("worker_exceptions"),
		status:             meter.StateSet("worker_status", metrix.WithStateSetStates(workerStatuses...)),
		requestHandlingStatus: meter.StateSet(
			"worker_request_handling_status",
			metrix.WithStateSetStates(requestHandlingStatuses...),
		),
		respawns:  meter.Counter("worker_respawns"),
		memoryRSS: meter.Gauge("worker_memory_rss"),
		memoryVSZ: meter.Gauge("worker_memory_vsz"),
	}
}
