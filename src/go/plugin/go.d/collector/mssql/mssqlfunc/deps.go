// SPDX-License-Identifier: GPL-3.0-or-later

// Package mssqlfunc implements the MSSQL diagnostic Functions.
package mssqlfunc

import (
	"context"
	"database/sql"
	"errors"
)

// ErrNotInitialized indicates that the collector has not created its pools yet.
var ErrNotInitialized = errors.New("collector is still initializing, please retry in a few seconds")

// Queryer exposes reads through a collector-owned pool or connection.
type Queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// ServerInfo is the server information needed to select diagnostic SQL and permissions.
type ServerInfo struct {
	MajorVersion            int
	AzureSQLDatabase        bool
	AzureSQLManagedInstance bool
}

// Deps provides access to collector-owned connections. DB serves the longer Functions
// and returns nil before initialization. They share a server snapshot with metrics.
type Deps interface {
	DB() Queryer
	ServerInfo() ServerInfo
	EnsureServerInfo(context.Context, Queryer) error

	// WithSession calls read on a dedicated connection with its own server properties.
	// It returns an error only if it cannot acquire or probe the connection.
	WithSession(ctx context.Context, read func(Queryer, ServerInfo)) error
}
