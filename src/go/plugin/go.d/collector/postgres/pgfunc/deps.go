// SPDX-License-Identifier: GPL-3.0-or-later

// Package pgfunc implements the PostgreSQL Functions.
package pgfunc

import (
	"context"
	"database/sql"
	"errors"
)

// queryer runs the queries of one Function request.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Deps provides connections to the DSN database and plan connections. The collector owns the pools; a Function
// closes only the connections it receives.
type Deps interface {
	// Conn returns a request connection and reports whether it came from the metrics pool.
	// It waits under ctx and returns ErrNotReady while the collector has no pool to offer.
	Conn(ctx context.Context) (conn *sql.Conn, sharedMetricsConn bool, err error)
	// PrivateConn checks out a Function session, returning ErrMetricsReserved when only the metrics pool is available.
	PrivateConn(ctx context.Context) (*sql.Conn, error)
	// PlanConnAllowed reports whether the collector can currently spare a private plan connection.
	PlanConnAllowed() bool
	// ConnectDatabase opens a connection of its own to the named database with the job's DSN and authentication,
	// outside the pools. The caller closes it.
	ConnectDatabase(ctx context.Context, database string) (PlanConn, error)
}

// PlanConn is a connection opened for one query-plan request. Query and SimpleQuery return the text of the first column of each row.
type PlanConn interface {
	// SimpleQuery runs sql over the simple query protocol, which runs every statement the text holds.
	SimpleQuery(ctx context.Context, sql string) ([]string, error)
	// Query runs one statement over the extended query protocol, where the server rejects a text holding several.
	Query(ctx context.Context, sql string, args ...string) ([]string, error)
	// QueryRow returns all text fields of exactly one row. It returns sql.ErrNoRows for zero rows. A SQL NULL is an error.
	QueryRow(ctx context.Context, sql string, args ...string) ([]string, error)
	// Parse makes the server parse sql over the extended query protocol without running it.
	Parse(ctx context.Context, sql string) error
	Close(ctx context.Context) error
}

// ErrNotReady reports that the collector has not created its connection pools yet.
var ErrNotReady = errors.New("collector is still initializing")

// ErrMetricsReserved reports that background capture must yield the connection to metrics.
var ErrMetricsReserved = errors.New("the metrics connection is reserved")
