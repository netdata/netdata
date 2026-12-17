// SPDX-License-Identifier: GPL-3.0-or-later

package pgbouncer

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

func (m *metrics) write(s *snapshot) {
	var clientConnections int64
	for name, db := range s.databases {
		m.writeDatabase(name, db, s.hasServerCancelStates)
		clientConnections += db.clActive + db.clWaiting + db.clCancelReq
	}
	m.clientUtilization.Observe(percentage(clientConnections, s.maxClientConn))
}

func (m *metrics) writeDatabase(name string, db *databaseSnapshot, hasServerCancelStates bool) {
	// Every call gets the same slice. A label set passed on its own would allocate one per call.
	labels := []metrix.LabelSet{m.meter.LabelSet(
		metrix.Label{
			Key:   "database",
			Value: name,
		},
		metrix.Label{
			Key:   "postgres_database",
			Value: db.postgresName,
		},
	)}

	m.clActive.Observe(float64(db.clActive), labels...)
	m.clWaiting.Observe(float64(db.clWaiting), labels...)
	m.clCancelReq.Observe(float64(db.clCancelReq), labels...)

	m.svActive.Observe(float64(db.svActive), labels...)
	m.svIdle.Observe(float64(db.svIdle), labels...)
	m.svUsed.Observe(float64(db.svUsed), labels...)
	m.svTested.Observe(float64(db.svTested), labels...)
	m.svLogin.Observe(float64(db.svLogin), labels...)
	if hasServerCancelStates {
		m.svActiveCancel.Observe(float64(db.svActiveCancel), labels...)
		m.svBeingCanceled.Observe(float64(db.svBeingCanceled), labels...)
	}
	m.serverUtilization.Observe(percentage(db.currentConnections, db.maxConnections), labels...)

	m.totalWaitTime.ObserveTotal(float64(db.totalWaitTime), labels...)
	m.maxWait.Observe(float64(db.maxWait), labels...)

	m.totalXactCount.ObserveTotal(float64(db.totalXactCount), labels...)
	m.totalXactTime.ObserveTotal(float64(db.totalXactTime), labels...)
	m.avgXactTime.Observe(float64(db.avgXactTime), labels...)

	m.totalQueryCount.ObserveTotal(float64(db.totalQueryCount), labels...)
	m.totalQueryTime.ObserveTotal(float64(db.totalQueryTime), labels...)
	m.avgQueryTime.Observe(float64(db.avgQueryTime), labels...)

	m.totalReceived.ObserveTotal(float64(db.totalReceived), labels...)
	m.totalSent.ObserveTotal(float64(db.totalSent), labels...)
}

// percentage is in whole percents. A limit of 0 means no limit, so it returns 0.
func percentage(value, limit int64) float64 {
	if limit == 0 {
		return 0
	}
	return float64(value * 100 / limit)
}
