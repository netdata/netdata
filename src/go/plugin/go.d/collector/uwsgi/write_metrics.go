// SPDX-License-Identifier: GPL-3.0-or-later

package uwsgi

import (
	"slices"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *metrics) write(workers []workerStats) {
	var tx, requests, harakiris, exceptions, respawns int64
	for i := range workers {
		w := &workers[i]
		tx += w.TX
		requests += w.Requests
		harakiris += w.HarakiriCount
		exceptions += w.Exceptions
		respawns += w.RespawnCount

		m.writeWorker(w)
	}

	m.workersTX.ObserveTotal(float64(tx))
	m.workersRequests.ObserveTotal(float64(requests))
	m.workersHarakiris.ObserveTotal(float64(harakiris))
	m.workersExceptions.ObserveTotal(float64(exceptions))
	m.workersRespawns.ObserveTotal(float64(respawns))
}

func (m *metrics) writeWorker(w *workerStats) {
	// Reuse the variadic argument slice across all observations for this worker.
	labels := []metrix.LabelSet{m.meter.LabelSet(metrix.Label{
		Key:   "worker_id",
		Value: strconv.Itoa(w.ID),
	})}

	m.workerTX.ObserveTotal(float64(w.TX), labels...)
	m.workerRequests.ObserveTotal(float64(w.Requests), labels...)
	m.workerDeltaRequests.ObserveTotal(float64(w.DeltaRequests), labels...)
	m.workerAvgRequestTime.Observe(float64(w.AvgRT), labels...)
	m.workerHarakiris.ObserveTotal(float64(w.HarakiriCount), labels...)
	m.workerExceptions.ObserveTotal(float64(w.Exceptions), labels...)
	m.workerRespawns.ObserveTotal(float64(w.RespawnCount), labels...)
	m.workerMemoryRSS.Observe(float64(w.RSS), labels...)
	m.workerMemoryVSZ.Observe(float64(w.VSZ), labels...)

	// Unknown status or accepting values leave all states in the corresponding set inactive.
	var status metrix.StateSetPoint
	if slices.Contains(workerStatuses, w.Status) {
		status.States = map[string]bool{w.Status: true}
	}
	m.workerStatus.ObserveStateSet(status, labels...)
	m.workerRequestHandlingStatus.ObserveStateSet(metrix.StateSetPoint{
		States: map[string]bool{
			"accepting":     w.Accepting == 1,
			"not_accepting": w.Accepting == 0,
		},
	}, labels...)
}
