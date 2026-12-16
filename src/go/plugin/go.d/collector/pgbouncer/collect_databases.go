// SPDX-License-Identifier: GPL-3.0-or-later

package pgbouncer

import "context"

func (c *Collector) collectDatabases(ctx context.Context, s *snapshot) error {
	var db string
	return c.collectQuery(ctx, queryShowDatabases, func(column, value string) {
		switch column {
		case "name":
			db = value
			s.database(db)
		case "database":
			s.postgresNames[db] = value
		case "max_connections":
			s.database(db).maxConnections = parseInt(value)
		case "current_connections":
			s.database(db).currentConnections = parseInt(value)
		}
	})
}

func (c *Collector) collectStats(ctx context.Context, s *snapshot) error {
	var db string
	return c.collectQuery(ctx, queryShowStats, func(column, value string) {
		switch column {
		case "database":
			db = value
			s.database(db)
		case "total_xact_count":
			s.database(db).totalXactCount = parseInt(value)
		case "total_query_count":
			s.database(db).totalQueryCount = parseInt(value)
		case "total_received":
			s.database(db).totalReceived = parseInt(value)
		case "total_sent":
			s.database(db).totalSent = parseInt(value)
		case "total_xact_time":
			s.database(db).totalXactTime = parseInt(value)
		case "total_query_time":
			s.database(db).totalQueryTime = parseInt(value)
		case "total_wait_time":
			s.database(db).totalWaitTime = parseInt(value)
		case "avg_xact_time":
			s.database(db).avgXactTime = parseInt(value)
		case "avg_query_time":
			s.database(db).avgQueryTime = parseInt(value)
		}
	})
}

func (c *Collector) collectPools(ctx context.Context, s *snapshot) error {
	// SHOW POOLS reports one row per (database, user).
	var db string
	return c.collectQuery(ctx, queryShowPools, func(column, value string) {
		switch column {
		case "database":
			db = value
			s.database(db)
		case "cl_active":
			s.database(db).clActive += parseInt(value)
		case "cl_waiting":
			s.database(db).clWaiting += parseInt(value)
		case "cl_cancel_req":
			s.database(db).clCancelReq += parseInt(value)
		case "sv_active":
			s.database(db).svActive += parseInt(value)
		case "sv_idle":
			s.database(db).svIdle += parseInt(value)
		case "sv_used":
			s.database(db).svUsed += parseInt(value)
		case "sv_tested":
			s.database(db).svTested += parseInt(value)
		case "sv_login":
			s.database(db).svLogin += parseInt(value)
		case "maxwait":
			s.database(db).maxWait += parseInt(value)
		case "maxwait_us":
			s.database(db).maxWaitUS += parseInt(value)
		}
	})
}

func (c *Collector) queryMaxClientConn(ctx context.Context) (int64, error) {
	var v int64
	var key string
	err := c.collectQuery(ctx, queryShowConfig, func(column, value string) {
		switch column {
		case "key":
			key = value
		case "value":
			if key == "max_client_conn" {
				v = parseInt(value)
			}
		}
	})
	return v, err
}
