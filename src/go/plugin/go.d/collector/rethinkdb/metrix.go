// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

var (
	requestStates  = []string{"success", "timeout"}
	requestSuccess = metrix.StateSetPoint{
		States: map[string]bool{"success": true},
	}
	requestTimeout = metrix.StateSetPoint{
		States: map[string]bool{"timeout": true},
	}
)

type metrics struct {
	meter                  metrix.SnapshotMeter
	success, timeout       metrix.SnapshotGauge
	connections, active    metrix.SnapshotGauge
	queries, read, written metrix.SnapshotCounter
	status                 metrix.StateSetInstrument
	server                 metrix.SnapshotMeasureSetGauge
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	return metrics{
		meter:       meter,
		success:     meter.Gauge("cluster_servers_stats_request_success"),
		timeout:     meter.Gauge("cluster_servers_stats_request_timeout"),
		connections: meter.Gauge("cluster_client_connections"),
		active:      meter.Gauge("cluster_clients_active"),
		queries:     meter.Counter("cluster_queries_total"),
		read:        meter.Counter("cluster_read_docs_total"),
		written:     meter.Counter("cluster_written_docs_total"),
		status: meter.StateSet("server_stats_request_status",
			metrix.WithStateSetMode(metrix.ModeEnum),
			metrix.WithStateSetStates(requestStates...),
		),
		// Only a snapshot gauge measure set can keep unavailable readings as gaps.
		// The template applies incremental to the three cumulative fields.
		server: meter.MeasureSetGauge("server", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "client_connections",
			},
			metrix.MeasureFieldSpec{
				Name: "clients_active",
			},
			metrix.MeasureFieldSpec{
				Name: "queries_total",
			},
			metrix.MeasureFieldSpec{
				Name: "read_docs_total",
			},
			metrix.MeasureFieldSpec{
				Name: "written_docs_total",
			},
		)),
	}
}

func (m *metrics) labels(uuid, name string) metrix.LabelSet {
	return m.meter.LabelSet(
		metrix.Label{
			Key:   "server_uuid",
			Value: uuid,
		},
		metrix.Label{
			Key:   "server_name",
			Value: name,
		},
	)
}

func (m *metrics) writeServer(srv serverStats, labels metrix.LabelSet) {
	q := srv.QueryEngine
	values := []float64{
		float64(q.ClientConnections),
		float64(q.ClientsActive),
		float64(q.QueriesTotal),
		float64(q.ReadDocsTotal),
		float64(q.WrittenDocsTotal),
	}
	status := requestSuccess
	if srv.Error != "" {
		status = requestTimeout
		for i := range values {
			values[i] = math.NaN()
		}
	}
	m.status.ObserveStateSet(status, labels)
	m.server.ObservePoint(metrix.MeasureSetPoint{
		Values: values,
	}, labels)
}

func (m *metrics) writeCluster(s clusterStats) {
	m.success.Observe(float64(s.success))
	m.timeout.Observe(float64(s.timeout))
	m.connections.Observe(float64(s.ClientConnections))
	m.active.Observe(float64(s.ClientsActive))
	m.queries.ObserveTotal(float64(s.QueriesTotal))
	m.read.ObserveTotal(float64(s.ReadDocsTotal))
	m.written.ObserveTotal(float64(s.WrittenDocsTotal))
}
