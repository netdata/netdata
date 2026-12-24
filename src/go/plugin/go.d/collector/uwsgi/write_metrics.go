// SPDX-License-Identifier: GPL-3.0-or-later

package uwsgi

import (
	"slices"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) writeMetrics(workers []workerStats) {
	c.serverMetrics.write(workers)

	for i := range workers {
		c.workerMetrics.write(&workers[i])
	}
}

func (m *serverMetrics) write(workers []workerStats) {
	var total workerStats
	for i := range workers {
		w := &workers[i]
		total.TX += w.TX
		total.Requests += w.Requests
		total.HarakiriCount += w.HarakiriCount
		total.Exceptions += w.Exceptions
		total.RespawnCount += w.RespawnCount
	}

	m.tx.ObserveTotal(float64(total.TX))
	m.requests.ObserveTotal(float64(total.Requests))
	m.harakiris.ObserveTotal(float64(total.HarakiriCount))
	m.exceptions.ObserveTotal(float64(total.Exceptions))
	m.respawns.ObserveTotal(float64(total.RespawnCount))
}

func (m *workerMetrics) write(w *workerStats) {
	// One slice for all calls, instead of one that each variadic call allocates.
	labels := []metrix.LabelSet{
		m.meter.LabelSet(metrix.Label{Key: "worker_id", Value: strconv.Itoa(w.ID)}),
	}

	m.tx.ObserveTotal(float64(w.TX), labels...)
	m.requests.ObserveTotal(float64(w.Requests), labels...)
	m.deltaRequests.ObserveTotal(float64(w.DeltaRequests), labels...)
	m.averageRequestTime.Observe(float64(w.AvgRT), labels...)
	m.harakiris.ObserveTotal(float64(w.HarakiriCount), labels...)
	m.exceptions.ObserveTotal(float64(w.Exceptions), labels...)
	m.status.ObserveStateSet(statusPoint(w.statusName()), labels...)
	m.requestHandlingStatus.ObserveStateSet(requestHandlingPoint(w.Accepting == 1), labels...)
	m.respawns.ObserveTotal(float64(w.RespawnCount), labels...)
	m.memoryRSS.Observe(float64(w.RSS), labels...)
	m.memoryVSZ.Observe(float64(w.VSZ), labels...)
}

// statusPoint has no active state for a status that uWSGI does not have today: the metric store rejects unknown states.
func statusPoint(status string) metrix.StateSetPoint {
	if !slices.Contains(workerStatuses, status) {
		return metrix.StateSetPoint{}
	}
	return metrix.StateSetPoint{
		States: map[string]bool{status: true},
	}
}

func requestHandlingPoint(accepting bool) metrix.StateSetPoint {
	return metrix.StateSetPoint{
		States: map[string]bool{
			"accepting":     accepting,
			"not_accepting": !accepting,
		},
	}
}
