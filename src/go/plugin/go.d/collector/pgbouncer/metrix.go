// SPDX-License-Identifier: GPL-3.0-or-later

package pgbouncer

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type metrics struct {
	meter metrix.SnapshotMeter

	clientUtilization metrix.SnapshotGauge

	clActive    metrix.SnapshotGauge
	clWaiting   metrix.SnapshotGauge
	clCancelReq metrix.SnapshotGauge

	svActive          metrix.SnapshotGauge
	svIdle            metrix.SnapshotGauge
	svUsed            metrix.SnapshotGauge
	svTested          metrix.SnapshotGauge
	svLogin           metrix.SnapshotGauge
	svActiveCancel    metrix.SnapshotGauge
	svBeingCanceled   metrix.SnapshotGauge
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
		meter: meter,

		clientUtilization: meter.Gauge("client_connections_utilization"),

		clActive:    meter.Gauge("cl_active"),
		clWaiting:   meter.Gauge("cl_waiting"),
		clCancelReq: meter.Gauge("cl_cancel_req"),

		svActive:          meter.Gauge("sv_active"),
		svIdle:            meter.Gauge("sv_idle"),
		svUsed:            meter.Gauge("sv_used"),
		svTested:          meter.Gauge("sv_tested"),
		svLogin:           meter.Gauge("sv_login"),
		svActiveCancel:    meter.Gauge("sv_active_cancel"),
		svBeingCanceled:   meter.Gauge("sv_being_canceled"),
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
