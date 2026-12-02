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

// Deps provides connections to the DSN database. The collector owns the pools; a Function closes only the
// connections it receives.
type Deps interface {
	// Conn returns a connection for one request, waiting for it under ctx. It returns ErrNotReady while the
	// collector has no pool to offer.
	Conn(ctx context.Context) (*sql.Conn, error)
}

// ErrNotReady reports that the collector has not created its connection pools yet.
var ErrNotReady = errors.New("collector is still initializing")
