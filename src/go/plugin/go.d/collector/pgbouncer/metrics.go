// SPDX-License-Identifier: GPL-3.0-or-later

package pgbouncer

type snapshot struct {
	maxClientConn int64
	dbs           map[string]*dbMetrics
	postgresNames map[string]string
}

func (s *snapshot) database(name string) *dbMetrics {
	db := s.dbs[name]
	if db == nil {
		db = &dbMetrics{}
		s.dbs[name] = db
	}
	return db
}

// dbMetrics combines the SHOW results for one PgBouncer database alias.
type dbMetrics struct {
	// command 'SHOW DATABASES;'
	maxConnections     int64
	currentConnections int64

	// command 'SHOW STATS;'
	// https://github.com/pgbouncer/pgbouncer/blob/9a346b0e451d842d7202abc3eccf0ff5a66b2dd6/src/stats.c#L76
	totalXactCount  int64 // v1.8+
	totalQueryCount int64 // v1.8+
	totalReceived   int64
	totalSent       int64
	totalXactTime   int64 // v1.8+
	totalQueryTime  int64
	totalWaitTime   int64 // v1.8+
	avgXactTime     int64 // v1.8+
	avgQueryTime    int64

	// command 'SHOW POOLS;'
	// https://github.com/pgbouncer/pgbouncer/blob/9a346b0e451d842d7202abc3eccf0ff5a66b2dd6/src/admin.c#L804
	clActive    int64
	clWaiting   int64
	clCancelReq int64
	svActive    int64
	svIdle      int64
	svUsed      int64
	svTested    int64
	svLogin     int64
	maxWait     int64
	maxWaitUS   int64 // v1.8+
}
