// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics struct {
	masterClient operationCounters // by operation
	masterDDL    operationCounters // by operation
	rpc          operationCounters // by service and operation
	ycql         operationCounters // by statement
	ysql         operationCounters // by statement
	connections  connectionMetrics
}

// operationCounters has a counter for each reading that the server reports for its operations.
type operationCounters map[operationReading]metrix.SnapshotCounterVec

type connectionMetrics struct {
	available   metrix.SnapshotGauge
	used        metrix.SnapshotGauge
	active      metrix.SnapshotGauge
	established metrix.SnapshotCounter
	overLimit   metrix.SnapshotCounter
}

func newCollectorMetrics(store metrix.CollectorStore) *collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	operations := meter.Vec("operation")
	services := meter.Vec("service", "operation")
	statements := meter.Vec("statement")

	return &collectorMetrics{
		masterClient: operationCounters{
			readingCount: operations.Counter("master_client_operations"),
			readingTime:  operations.Counter("master_client_latency"),
		},
		masterDDL: operationCounters{
			readingCount: operations.Counter("master_ddl_operations"),
			readingTime:  operations.Counter("master_ddl_latency"),
		},
		rpc: operationCounters{
			readingCount:         services.Counter("rpc_operations"),
			readingTime:          services.Counter("rpc_latency"),
			readingRequestBytes:  services.Counter("rpc_received"),
			readingResponseBytes: services.Counter("rpc_sent"),
		},
		ycql: operationCounters{
			readingCount: statements.Counter("ycql_statements"),
			readingTime:  statements.Counter("ycql_latency"),
		},
		ysql: operationCounters{
			readingCount: statements.Counter("ysql_statements"),
			readingTime:  statements.Counter("ysql_latency"),
		},
		connections: connectionMetrics{
			available:   meter.Gauge("ysql_connections_available"),
			used:        meter.Gauge("ysql_connections_used"),
			active:      meter.Gauge("ysql_connections_active"),
			established: meter.Counter("ysql_connections_established"),
			overLimit:   meter.Counter("ysql_connections_over_limit"),
		},
	}
}
