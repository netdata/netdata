// SPDX-License-Identifier: GPL-3.0-or-later

package pgbouncer

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlquery"
)

// https://www.pgbouncer.org/usage.html#show-commands
const (
	queryShowVersion   = "SHOW VERSION;"
	queryShowConfig    = "SHOW CONFIG;"
	queryShowDatabases = "SHOW DATABASES;"
	queryShowStats     = "SHOW STATS;"
	queryShowPools     = "SHOW POOLS;"
)

func (c *Collector) readConfig(ctx context.Context, s *snapshot) error {
	return c.forEachRow(ctx, queryShowConfig, func(r row) {
		if r["key"] == "max_client_conn" {
			s.maxClientConn = r.int("value")
		}
	})
}

func (c *Collector) readDatabases(ctx context.Context, s *snapshot) error {
	return c.forEachRow(ctx, queryShowDatabases, func(r row) {
		db := s.database(r["name"])
		db.postgresName = r["database"]
		db.maxConnections = r.int("max_connections")
		db.currentConnections = r.int("current_connections")
	})
}

func (c *Collector) readStats(ctx context.Context, s *snapshot) error {
	return c.forEachRow(ctx, queryShowStats, func(r row) {
		db := s.database(r["database"])
		db.totalXactCount = r.int("total_xact_count")
		db.totalQueryCount = r.int("total_query_count")
		db.totalReceived = r.int("total_received")
		db.totalSent = r.int("total_sent")
		db.totalXactTime = r.int("total_xact_time")
		db.totalQueryTime = r.int("total_query_time")
		db.totalWaitTime = r.int("total_wait_time")
		db.avgXactTime = r.int("avg_xact_time")
		db.avgQueryTime = r.int("avg_query_time")
	})
}

// readPools joins the pools of a database: SHOW POOLS returns one for every user.
func (c *Collector) readPools(ctx context.Context, s *snapshot) error {
	return c.forEachRow(ctx, queryShowPools, func(r row) {
		_, s.hasServerCancelStates = r["sv_active_cancel"]

		db := s.database(r["database"])
		db.clActive += r.int("cl_active")
		db.clWaiting += r.int("cl_waiting")
		// PgBouncer 1.18 replaced cl_cancel_req with the other two.
		db.clCancelReq += r.int("cl_cancel_req") + r.int("cl_active_cancel_req") + r.int("cl_waiting_cancel_req")
		db.svActive += r.int("sv_active")
		db.svIdle += r.int("sv_idle")
		db.svUsed += r.int("sv_used")
		db.svTested += r.int("sv_tested")
		db.svLogin += r.int("sv_login")
		db.svActiveCancel += r.int("sv_active_cancel")
		db.svBeingCanceled += r.int("sv_being_canceled")
		db.maxWait = max(db.maxWait, r.int("maxwait")*1e6+r.int("maxwait_us"))
	})
}

// row holds the values of one result row by column.
type row map[string]string

// int returns 0 for a column that the server version does not have.
func (r row) int(column string) int64 {
	v, _ := strconv.ParseInt(r[column], 10, 64)
	return v
}

// forEachRow reuses one row, so handle must not keep it.
func (c *Collector) forEachRow(ctx context.Context, query string, handle func(row)) error {
	c.Debugf("executing query: %s", query)

	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	r := make(row)
	_, err := sqlquery.QueryRows(ctx, c.db, query, func(column, value string, rowEnd bool) {
		r[column] = value
		if rowEnd {
			handle(r)
		}
	})
	if err != nil {
		return fmt.Errorf("%s: %w", strings.TrimSuffix(query, ";"), err)
	}
	return nil
}
