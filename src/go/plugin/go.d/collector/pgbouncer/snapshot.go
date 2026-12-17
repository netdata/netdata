// SPDX-License-Identifier: GPL-3.0-or-later

package pgbouncer

// snapshot is what one poll read from PgBouncer.
type snapshot struct {
	maxClientConn int64
	databases     map[string]*databaseSnapshot // by the name that clients connect to

	// hasServerCancelStates tells whether SHOW POOLS has svActiveCancel and svBeingCanceled, added in PgBouncer 1.18.
	hasServerCancelStates bool
}

// database returns the entry of a database and adds it when the poll has not seen it yet.
func (s *snapshot) database(name string) *databaseSnapshot {
	db, ok := s.databases[name]
	if !ok {
		db = &databaseSnapshot{}
		s.databases[name] = db
	}
	return db
}

// databaseSnapshot joins the rows of one PgBouncer database. The field names follow the columns, and times are in
// microseconds.
type databaseSnapshot struct {
	// SHOW DATABASES
	postgresName       string // the PostgreSQL database behind it
	maxConnections     int64
	currentConnections int64

	// SHOW STATS
	totalXactCount  int64
	totalQueryCount int64
	totalReceived   int64
	totalSent       int64
	totalXactTime   int64
	totalQueryTime  int64
	totalWaitTime   int64
	avgXactTime     int64
	avgQueryTime    int64

	// SHOW POOLS, summed over the users of the database
	clActive        int64
	clWaiting       int64
	clCancelReq     int64 // cancel requests, forwarded to PostgreSQL or not
	svActive        int64
	svIdle          int64
	svUsed          int64
	svTested        int64
	svLogin         int64
	svActiveCancel  int64
	svBeingCanceled int64

	maxWait int64 // SHOW POOLS, the longest of any user
}
