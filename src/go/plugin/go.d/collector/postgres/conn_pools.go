// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql/driver"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// refusedConnRetryInterval is how long the collector waits before it opens a connection of the same kind again after
// the server refused one because of a connection limit: Functions share the metrics connection meanwhile, and a
// refused per-database connection waits. It equals the connection lifetime, so on a role limited to one connection
// the Functions try their own connection once per lifetime while they are in use.
const refusedConnRetryInterval = connMaxLifetime

// functionsShareMetricsConn reports whether a Function must use the metrics connection: during the shared period
// after a refusal, or while the metrics pool holds no session.
func (c *Collector) functionsShareMetricsConn() bool {
	if time.Now().UnixNano() < c.functionsShareMetricsUntil.Load() {
		return true
	}
	metrics := c.metricsDB.Load()
	return metrics != nil && metrics.Stats().OpenConnections == 0
}

// shareMetricsConnAfterRefusal makes Functions share the metrics connection for refusedConnRetryInterval after the
// server refused a metrics or Function connection because of a connection limit. The pool counts a session the server
// has already closed, so a Function can still take the only slot while metrics reconnect; the refusal metrics then
// get keeps Functions off their own pool, which bounds such failures to one per interval.
func (c *Collector) shareMetricsConnAfterRefusal(err error) {
	until := time.Now().Add(refusedConnRetryInterval).UnixNano()
	if c.functionsShareMetricsUntil.Swap(until) == 0 {
		c.Warningf("Functions share the metrics connection: the server refused a connection (%v); "+
			"they try their own again every %s", err, refusedConnRetryInterval)
		return
	}
	c.Debugf("Functions share the metrics connection for %s: the server refused a connection (%v)",
		refusedConnRetryInterval, err)
}

// refusalObserver is a connector that reports the connections the server refuses because of a connection limit.
// The metrics and Function pools dial through one, so a refusal is seen wherever it happens, including the reconnects
// database/sql makes inside metric queries. Per-database pools do not: their queries never fail a collection, and a
// limit there can be the database's own, which Function sessions do not count against.
type refusalObserver struct {
	driver.Connector
	refused func(error)
}

func (o refusalObserver) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := o.Connector.Connect(ctx)
	if connectionLimitReached(err) {
		o.refused(err)
	}
	return conn, err
}

// sqlStateTooManyConnections is the SQLSTATE of a connection refused because the role, the database or the server
// reached its connection limit.
const sqlStateTooManyConnections = "53300"

func connectionLimitReached(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == sqlStateTooManyConnections
}
