// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type collectorMetrics struct {
	masterClient, masterDDL metrix.SnapshotMeasureSetGaugeVec
	ycql, ysql              metrix.SnapshotMeasureSetGaugeVec
	rpc                     metrix.SnapshotMeasureSetGaugeVec
	connections             metrix.SnapshotMeasureSetGauge

	services   map[string]bool
	operations map[string]operation
}

// The count family discovers an operation. Retain its source names, never its readings.
type operation struct {
	gauge               metrix.SnapshotMeasureSetGauge
	sum, received, sent string
}

// A snapshot gauge can leave individual fields empty, including counters missing on
// the first poll. The charts apply incremental algorithms to the cumulative fields.
func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	latency := metrix.WithMeasureSetFields(
		metrix.MeasureFieldSpec{
			Name: "count",
		},
		metrix.MeasureFieldSpec{
			Name: "sum",
		},
	)
	ops := meter.Vec("operation")
	statements := meter.Vec("statement")
	return collectorMetrics{
		masterClient: ops.MeasureSetGauge("master_client", latency),
		masterDDL:    ops.MeasureSetGauge("master_ddl", latency),
		ycql:         statements.MeasureSetGauge("ycql", latency),
		ysql:         statements.MeasureSetGauge("ysql", latency),
		rpc: meter.Vec("service", "operation").MeasureSetGauge("rpc", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "count",
			},
			metrix.MeasureFieldSpec{
				Name: "sum",
			},
			metrix.MeasureFieldSpec{
				Name: "received",
			},
			metrix.MeasureFieldSpec{
				Name: "sent",
			},
		)),
		connections: meter.MeasureSetGauge("connections", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "available",
			},
			metrix.MeasureFieldSpec{
				Name: "used",
			},
			metrix.MeasureFieldSpec{
				Name: "active",
			},
			metrix.MeasureFieldSpec{
				Name: "established",
			},
			metrix.MeasureFieldSpec{
				Name: "over_limit",
			},
		)),
		services:   make(map[string]bool),
		operations: make(map[string]operation),
	}
}

const consensusService = "ConsensusService"

func (m *collectorMetrics) bindOperation(base string) (operation, string) {
	var op operation
	var service string
	if name, ok := strings.CutPrefix(base, metricPxMasterLatencyMasterClient+"_"); ok {
		op.gauge = m.masterClient.WithLabelValues(name)
	} else if name, ok := strings.CutPrefix(base, metricPxMasterLatencyMasterDdl+"_"); ok {
		op.gauge = m.masterDDL.WithLabelValues(name)
	} else if name, ok := strings.CutPrefix(base, metricPxServerLatencyConsensusService+"_"); ok {
		service = consensusService
		op.gauge = m.rpc.WithLabelValues(service, name)
		op.received = metricPxServerResponseBytesConsensusService + "_" + name
		op.sent = metricPxServerRequestBytesConsensusService + "_" + name
	} else if suffix, ok := strings.CutPrefix(base, metricPxTserverHandlerLatency+"_"); ok {
		svc, name, ok := strings.Cut(suffix, "_")
		if !ok || svc == "" || name == "" {
			return operation{}, ""
		}
		service = svc
		op.gauge = m.rpc.WithLabelValues(service, name)
		op.received = metricPxTserverResponseBytes + "_" + suffix
		op.sent = metricPxTserverRequestBytes + "_" + suffix
	} else if strings.HasSuffix(base, "Stmt") || strings.HasSuffix(base, "Stmts") {
		if name, ok := strings.CutPrefix(base, metricPxYCQLLatencySQLProcessor+"_"); ok {
			op.gauge = m.ycql.WithLabelValues(name)
		} else if name, ok := strings.CutPrefix(base, metricPxYSQLLatencySQLProcessor+"_"); ok {
			op.gauge = m.ysql.WithLabelValues(name)
		}
	}
	if op.gauge != nil {
		op.sum = base + "_sum"
	}
	return op, service
}
