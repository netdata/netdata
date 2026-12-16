// SPDX-License-Identifier: GPL-3.0-or-later

package pgbouncer

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type metrics struct {
	meter             metrix.SnapshotMeter
	clientUtilization metrix.SnapshotGauge

	clActive    metrix.SnapshotGauge
	clWaiting   metrix.SnapshotGauge
	clCancelReq metrix.SnapshotGauge

	svActive          metrix.SnapshotGauge
	svIdle            metrix.SnapshotGauge
	svUsed            metrix.SnapshotGauge
	svTested          metrix.SnapshotGauge
	svLogin           metrix.SnapshotGauge
	serverUtilization metrix.SnapshotGauge

	totalWaitTime metrix.SnapshotCounter
	maxWait       metrix.SnapshotGauge

	totalXactCount metrix.SnapshotCounter
	totalXactTime  metrix.SnapshotCounter
	avgXactTime    metrix.SnapshotGauge

	totalQueryCount metrix.SnapshotCounter
	totalQueryTime  metrix.SnapshotCounter
	avgQueryTime    metrix.SnapshotGauge

	totalReceived metrix.SnapshotCounter
	totalSent     metrix.SnapshotCounter
}

func newMetrics(store metrix.CollectorStore) *metrics {
	meter := store.Write().SnapshotMeter("")
	return &metrics{
		meter:             meter,
		clientUtilization: meter.Gauge("client_connections_utilization"),

		clActive:    meter.Gauge("cl_active"),
		clWaiting:   meter.Gauge("cl_waiting"),
		clCancelReq: meter.Gauge("cl_cancel_req"),

		svActive:          meter.Gauge("sv_active"),
		svIdle:            meter.Gauge("sv_idle"),
		svUsed:            meter.Gauge("sv_used"),
		svTested:          meter.Gauge("sv_tested"),
		svLogin:           meter.Gauge("sv_login"),
		serverUtilization: meter.Gauge("server_connections_utilization"),

		totalWaitTime: meter.Counter("total_wait_time"),
		maxWait:       meter.Gauge("maxwait"),

		totalXactCount: meter.Counter("total_xact_count"),
		totalXactTime:  meter.Counter("total_xact_time"),
		avgXactTime:    meter.Gauge("avg_xact_time"),

		totalQueryCount: meter.Counter("total_query_count"),
		totalQueryTime:  meter.Counter("total_query_time"),
		avgQueryTime:    meter.Gauge("avg_query_time"),

		totalReceived: meter.Counter("total_received"),
		totalSent:     meter.Counter("total_sent"),
	}
}

func (m *metrics) write(s *snapshot) {
	var clientConns int64
	for name, db := range s.dbs {
		labels := []metrix.LabelSet{m.meter.LabelSet(
			metrix.Label{Key: "database", Value: name},
			metrix.Label{Key: "postgres_database", Value: s.postgresNames[name]},
		)}

		m.clActive.Observe(float64(db.clActive), labels...)
		m.clWaiting.Observe(float64(db.clWaiting), labels...)
		m.clCancelReq.Observe(float64(db.clCancelReq), labels...)

		m.svActive.Observe(float64(db.svActive), labels...)
		m.svIdle.Observe(float64(db.svIdle), labels...)
		m.svUsed.Observe(float64(db.svUsed), labels...)
		m.svTested.Observe(float64(db.svTested), labels...)
		m.svLogin.Observe(float64(db.svLogin), labels...)
		m.serverUtilization.Observe(float64(calcPercentage(db.currentConnections, db.maxConnections)), labels...)

		m.totalWaitTime.ObserveTotal(float64(db.totalWaitTime), labels...)
		m.maxWait.Observe(float64(db.maxWait*1e6+db.maxWaitUS), labels...)

		m.totalXactCount.ObserveTotal(float64(db.totalXactCount), labels...)
		m.totalXactTime.ObserveTotal(float64(db.totalXactTime), labels...)
		m.avgXactTime.Observe(float64(db.avgXactTime), labels...)

		m.totalQueryCount.ObserveTotal(float64(db.totalQueryCount), labels...)
		m.totalQueryTime.ObserveTotal(float64(db.totalQueryTime), labels...)
		m.avgQueryTime.Observe(float64(db.avgQueryTime), labels...)

		m.totalReceived.ObserveTotal(float64(db.totalReceived), labels...)
		m.totalSent.ObserveTotal(float64(db.totalSent), labels...)
		clientConns += db.clActive + db.clWaiting + db.clCancelReq
	}
	m.clientUtilization.Observe(float64(calcPercentage(clientConns, s.maxClientConn)))
}

func calcPercentage(value, total int64) int64 {
	if total == 0 {
		return 0
	}
	return value * 100 / total
}
