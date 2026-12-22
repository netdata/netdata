// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *metrics) write(servers []serverStats) {
	var total queryEngineStats
	var timeouts int
	for _, srv := range servers {
		m.writeServer(srv)
		if srv.timedOut() {
			timeouts++
			continue
		}
		total.add(srv.QueryEngine)
	}

	m.cluster.serversSuccess.Observe(float64(len(servers) - timeouts))
	m.cluster.serversTimeout.Observe(float64(timeouts))
	m.cluster.clientConnections.Observe(float64(total.ClientConnections))
	m.cluster.clientsActive.Observe(float64(total.ClientsActive))
	m.cluster.queries.ObserveTotal(float64(total.QueriesTotal))
	m.cluster.readDocs.ObserveTotal(float64(total.ReadDocsTotal))
	m.cluster.writtenDocs.ObserveTotal(float64(total.WrittenDocsTotal))
}

func (m *metrics) writeServer(srv serverStats) {
	labels := m.meter.LabelSet(
		metrix.Label{
			Key:   "server_uuid",
			Value: srv.ID.uuid(),
		},
		metrix.Label{
			Key:   "server_name",
			Value: srv.Name,
		},
	)

	status := requestSuccess
	if srv.timedOut() {
		status = requestTimeout
	}
	m.server.requestStatus.ObserveStateSet(metrix.StateSetPoint{
		States: map[string]bool{status: true},
	}, labels)
	m.server.queryEngine.ObservePoint(metrix.MeasureSetPoint{
		Values: queryEngineValues(srv),
	}, labels)
}

// queryEngineValues follows the order of queryEngineFields. NaN marks a missing value, which the charts show as a gap.
func queryEngineValues(srv serverStats) []metrix.SampleValue {
	if srv.timedOut() {
		nan := math.NaN()
		return []metrix.SampleValue{nan, nan, nan, nan, nan}
	}
	stats := srv.QueryEngine
	return []metrix.SampleValue{
		float64(stats.ClientConnections),
		float64(stats.ClientsActive),
		float64(stats.QueriesTotal),
		float64(stats.ReadDocsTotal),
		float64(stats.WrittenDocsTotal),
	}
}
