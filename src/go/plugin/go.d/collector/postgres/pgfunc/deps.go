// SPDX-License-Identifier: GPL-3.0-or-later

// Package pgfunc implements the PostgreSQL Functions.
package pgfunc

import (
	"context"
	"database/sql"
)

// Queryer exposes reads through the collector-owned Function connection pool.
type Queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Deps provides the Function connection pool for the DSN database. DB returns nil before the collector
// initializes it. The collector owns connection lifetime; Functions never open or close a pool.
type Deps interface {
	DB() Queryer
}
