// SPDX-License-Identifier: GPL-3.0-or-later

// Package pgfunc implements the PostgreSQL Functions.
package pgfunc

import (
	"context"
	"database/sql"
	"errors"
)

// Queryer runs the queries of one Function request.
type Queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Deps provides connections to the DSN database and plan connections. The collector owns the pools; a Function
// closes only the connections it receives.
type Deps interface {
	// Conn returns a connection for one request, waiting for it under ctx. It returns ErrNotReady while the
	// collector has no pool to offer.
	Conn(ctx context.Context) (*sql.Conn, error)
	// ConnectDatabase opens a connection of its own to the named database with the job's DSN and authentication,
	// outside the pools. The caller closes it.
	ConnectDatabase(ctx context.Context, database string) (PlanConn, error)
}

// PlanConn is a connection opened for one query-plan request. Rows come back as the text of their first column.
type PlanConn interface {
	// SimpleQuery runs sql over the simple query protocol, which runs every statement the text holds.
	SimpleQuery(ctx context.Context, sql string) ([]string, error)
	// Query runs one statement over the extended query protocol, where the server rejects a text holding several.
	Query(ctx context.Context, sql string, args ...string) ([]string, error)
	// Parse makes the server parse sql over the extended query protocol without running it.
	Parse(ctx context.Context, sql string) error
	Close(ctx context.Context) error
}

// ErrNotReady reports that the collector has not created its connection pools yet.
var ErrNotReady = errors.New("collector is still initializing")
