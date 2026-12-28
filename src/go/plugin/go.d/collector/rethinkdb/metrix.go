// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

const (
	requestSuccess = "success"
	requestTimeout = "timeout"
)

var requestStatuses = []string{requestSuccess, requestTimeout}

type metrics struct {
	meter   metrix.SnapshotMeter
	cluster clusterMetrics
	server  serverMetrics
}

type clusterMetrics struct {
	serversSuccess metrix.SnapshotGauge
	serversTimeout metrix.SnapshotGauge

	clientConnections metrix.SnapshotGauge
	clientsActive     metrix.SnapshotGauge
	queries           metrix.SnapshotCounter
	readDocs          metrix.SnapshotCounter
	writtenDocs       metrix.SnapshotCounter
}

type serverMetrics struct {
	requestStatus metrix.StateSetInstrument
	// queryEngine has the fields of queryEngineFields. The totals are gauges too: counters cannot represent the missing
	// values of a server that timed out. The charts apply the incremental algorithm.
	queryEngine metrix.SnapshotMeasureSetGauge
}

var queryEngineFields = []metrix.MeasureFieldSpec{
	{Name: "client_connections"},
	{Name: "clients_active"},
	{Name: "queries_total"},
	{Name: "read_docs_total"},
	{Name: "written_docs_total"},
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	return metrics{
		meter: meter,
		cluster: clusterMetrics{
			serversSuccess:    meter.Gauge("cluster_servers_stats_request_success"),
			serversTimeout:    meter.Gauge("cluster_servers_stats_request_timeout"),
			clientConnections: meter.Gauge("cluster_client_connections"),
			clientsActive:     meter.Gauge("cluster_clients_active"),
			queries:           meter.Counter("cluster_queries_total"),
			readDocs:          meter.Counter("cluster_read_docs_total"),
			writtenDocs:       meter.Counter("cluster_written_docs_total"),
		},
		server: serverMetrics{
			requestStatus: meter.StateSet(
				"server_stats_request_status",
				metrix.WithStateSetMode(metrix.ModeEnum),
				metrix.WithStateSetStates(requestStatuses...),
			),
			queryEngine: meter.MeasureSetGauge("server", metrix.WithMeasureSetFields(queryEngineFields...)),
		},
	}
}
