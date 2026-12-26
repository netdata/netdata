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

// forEachRow runs a statement and calls scan for each row of its result.
func forEachRow(ctx context.Context, db Queryer, scan func(*sql.Rows) error, statement string, args ...any) error {
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Major versions of SQL Server.
const (
	majorVersion2016 = 13
	majorVersion2017 = 14
	majorVersion2022 = 16
)

// ServerInfo is the server information needed to select diagnostic SQL and permissions.
type ServerInfo struct {
	MajorVersion            int
	AzureSQLDatabase        bool
	AzureSQLManagedInstance bool
}

// ServerInfoFunc interprets the properties of a server.
type ServerInfoFunc func(version string, edition int) ServerInfo

// Deps provides access to collector-owned pools. DB returns nil before
// initialization. Unpinned reads share the metrics server snapshot.
type Deps interface {
	DB() Queryer
	ServerInfo() ServerInfo
	EnsureServerInfo(context.Context, Queryer) error

	// Pin the session or Function pool connection for the callback, including
	// its own server probe. Only acquisition and probe failures return here.
	WithSession(ctx context.Context, read func(Queryer, ServerInfo)) error
	WithFunctionConnection(ctx context.Context, read func(Queryer, ServerInfo)) error
}
