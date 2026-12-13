// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// operation names a collection query whose own failure skips it for a while instead of failing the collection cycle.
type operation uint8

const (
	opServerFacts operation = iota
	opMaxConnections
	opMaxLocksHeld
	opConnectionsUsed
	opConnectionsState
	opCheckpoints
	opUptime
	opTXIDWraparound
	opWALWrites
	opCatalogRelations
	opAutovacuumWorkers
	opXactQueryRunningTime
	opActiveSessions
	opWALFiles
	opWALArchiveFiles
	opStandbyWALDelta
	opStandbyWALLag
	opReplicationSlotFiles
	opDatabaseStats
	opDatabaseSize
	opDatabaseConflicts
	opDatabaseLocks
	opConnectableDatabases
	// Per-database queries.
	opTableStats
	opTableIO
	opIndexStats
	opBloat
	opNullColumns

	opCount
)

var operationNames = [opCount]string{
	opServerFacts:          "server version, role and recovery state",
	opMaxConnections:       "max connections setting",
	opMaxLocksHeld:         "max locks held setting",
	opConnectionsUsed:      "server connections used",
	opConnectionsState:     "server connections state",
	opCheckpoints:          "checkpoints",
	opUptime:               "server uptime",
	opTXIDWraparound:       "txid wraparound",
	opWALWrites:            "WAL writes",
	opCatalogRelations:     "catalog relations",
	opAutovacuumWorkers:    "autovacuum workers",
	opXactQueryRunningTime: "transaction and query running time",
	opActiveSessions:       "active sessions",
	opWALFiles:             "WAL files",
	opWALArchiveFiles:      "WAL archive files",
	opStandbyWALDelta:      "replication standby WAL delta",
	opStandbyWALLag:        "replication standby WAL lag",
	opReplicationSlotFiles: "replication slot files",
	opDatabaseStats:        "database statistics",
	opDatabaseSize:         "database size",
	opDatabaseConflicts:    "database conflicts",
	opDatabaseLocks:        "database locks",
	opConnectableDatabases: "connectable databases",
	opTableStats:           "table statistics",
	opTableIO:              "table I/O statistics",
	opIndexStats:           "index statistics",
	opBloat:                "bloat estimates",
	opNullColumns:          "column statistics",
}

func (op operation) String() string { return operationNames[op] }

// queryRetryMax caps the delay before a failing query runs again. It equals the warning window, so a query that keeps
// failing logs one warning per attempt once its delay reaches the cap.
const queryRetryMax = queryWarningEvery

// queryKey identifies a query and, for a per-database query, its database ("" for the DSN database).
type queryKey struct {
	op       operation
	database string
}

// queryBackoff delays the next attempt of a query after consecutive failures of its own.
type queryBackoff struct {
	failures int
	retryAt  time.Time
}

// queryStatus holds the failure state of the collection queries across cycles and what the current cycle read.
type queryStatus struct {
	backoff map[queryKey]*queryBackoff
	// ok marks the server-wide queries that succeeded in this cycle: only their metrics are written.
	ok [opCount]bool
	// timeouts counts the server-wide queries that timed out in this cycle.
	timeouts int
}

func newQueryStatus() queryStatus {
	return queryStatus{
		backoff: make(map[queryKey]*queryBackoff),
	}
}

func (s *queryStatus) beginCycle() {
	s.ok = [opCount]bool{}
	s.timeouts = 0
}

// due reports whether the query may run in the cycle that started at now. Half an update interval absorbs scheduling
// jitter, so a query delayed by one interval runs in the next cycle.
func (s *queryStatus) due(key queryKey, now time.Time, interval time.Duration) bool {
	b := s.backoff[key]
	return b == nil || !now.Add(interval/2).Before(b.retryAt)
}

func (s *queryStatus) succeeded(key queryKey) {
	delete(s.backoff, key)
}

// failed delays the query: one interval (how often the query runs) after its first failure, twice the previous delay
// after each further one, up to queryRetryMax or the interval when it is longer. It returns the delay.
func (s *queryStatus) failed(key queryKey, now time.Time, interval time.Duration) time.Duration {
	b := s.backoff[key]
	if b == nil {
		b = &queryBackoff{}
		s.backoff[key] = b
	}
	b.failures++
	maxDelay := max(queryRetryMax, interval)
	delay := maxDelay
	if shift := b.failures - 1; shift < 16 {
		delay = min(interval<<shift, maxDelay)
	}
	b.retryAt = now.Add(delay)
	return delay
}

// forgetDatabase drops the state of the per-database queries of a database that is no longer collected.
func (s *queryStatus) forgetDatabase(dbname string) {
	for key := range s.backoff {
		if key.database == dbname {
			delete(s.backoff, key)
		}
	}
}

func (c *Collector) updateInterval() time.Duration {
	return max(time.Duration(c.UpdateEvery)*time.Second, time.Second)
}

// runQuery runs a server-wide collection query unless it waits for a retry. It returns an error only when the cycle
// cannot go on: the connection failed, or a second query timed out in this cycle (a server that does not answer within
// the timeout would make every remaining query wait for it; pgx cancels the timed-out statement and closes its
// session). A failure of the query itself is logged, delays its next attempt and leaves its metrics unwritten.
func (c *Collector) runQuery(now time.Time, op operation, run func() error) error {
	key := queryKey{
		op: op,
	}
	if !c.queries.due(key, now, c.updateInterval()) {
		return nil
	}
	err := run()
	if err == nil {
		c.queries.succeeded(key)
		c.queries.ok[op] = true
		return nil
	}
	if connectionLost(err) {
		return fmt.Errorf("querying PostgreSQL %s: %v", op, err)
	}
	delay := c.queries.failed(key, now, c.updateInterval())
	if queryTimedOut(err) {
		if c.queries.timeouts++; c.queries.timeouts > 1 {
			return fmt.Errorf("querying PostgreSQL %s: %v (a second query timed out in this collection)", op, err)
		}
	}
	c.Limit("postgres:"+op.String(), 1, queryWarningEvery).
		Warningf("querying PostgreSQL %s: %v; trying again in %s", op, err, delay)
	return nil
}

// collectionQuery is a server-wide query of a cycle. enabled is false when the server cannot answer it: its version,
// the monitoring role or the recovery state rule it out.
type collectionQuery struct {
	op      operation
	run     func() error
	enabled bool
}

// runQueries runs the enabled queries in order and stops at the first error runQuery returns.
func (c *Collector) runQueries(now time.Time, queries []collectionQuery) error {
	for _, q := range queries {
		if !q.enabled {
			continue
		}
		if err := c.runQuery(now, q.op, q.run); err != nil {
			return err
		}
	}
	return nil
}

// runDatabaseQuery runs a query in one database unless it waits for a retry, and reports whether it succeeded. interval
// is how often the query runs. Its failures never stop the cycle: a connection failure is retried in its next run, a
// failure of the query itself delays its next attempt like a server-wide query.
func (c *Collector) runDatabaseQuery(
	now time.Time,
	op operation,
	interval time.Duration,
	dbname string,
	run func() error,
) bool {
	key := queryKey{
		op:       op,
		database: dbname,
	}
	if !c.queries.due(key, now, interval) {
		return false
	}
	err := run()
	if err == nil {
		c.queries.succeeded(key)
		return true
	}
	if !connectionLost(err) {
		delay := c.queries.failed(key, now, interval)
		err = fmt.Errorf("%v; trying again in %s", err, delay)
	}
	c.warnDatabaseQuery(op.String(), dbname, err)
	return false
}

// connectionLost reports whether err means that the session failed or could not be opened, rather than that the
// statement failed. PostgreSQL ends a session with a FATAL or PANIC error and fails a statement with an ERROR, after
// which the session goes on. pgx reports a failed connection attempt, also one a query starts, as
// *pgconn.ConnectError, and database/sql reports a session it cannot use as driver.ErrBadConn.
func connectionLost(err error) bool {
	var connectErr *pgconn.ConnectError
	if errors.As(err, &connectErr) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		// SeverityUnlocalized needs PostgreSQL 9.6; before it the severity may be translated.
		severity := cmp.Or(pgErr.SeverityUnlocalized, pgErr.Severity)
		return severity == "FATAL" || severity == "PANIC" ||
			strings.HasPrefix(pgErr.Code, sqlStateClassConnectionException)
	}
	if errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone) || errors.Is(err, pgconn.ErrConnClosed) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && !netErr.Timeout()
}

// sqlStateClassConnectionException is the SQLSTATE class of connection failures.
const sqlStateClassConnectionException = "08"

// queryTimedOut reports whether err is a timeout: pgx reports a query that reached its context deadline as a pgconn
// timeout error.
func queryTimedOut(err error) bool {
	if pgconn.Timeout(err) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
