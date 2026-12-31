// SPDX-License-Identifier: GPL-3.0-or-later

// Package mssqlfunc implements the MSSQL diagnostic Functions.
package mssqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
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

// forEachResult runs a batch and calls the function of each result for its rows. The batch can leave out the last ones.
func forEachResult(ctx context.Context, db Queryer, statement string, scans ...func(*sql.Rows) error) error {
	rows, err := db.QueryContext(ctx, statement)
	if err != nil {
		return err
	}
	defer rows.Close()

	for i, scan := range scans {
		if i > 0 && !rows.NextResultSet() {
			break
		}
		for rows.Next() {
			if err := scan(rows); err != nil {
				return err
			}
		}
	}
	return rows.Err()
}

// lowerColumnNames returns the names of the columns of a result, in lower case.
func lowerColumnNames(rows *sql.Rows) (map[string]bool, error) {
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	names := make(map[string]bool, len(columns))
	for _, name := range columns {
		names[strings.ToLower(name)] = true
	}
	return names, nil
}

// Major versions of SQL Server.
const (
	majorVersion2016 = 13
	majorVersion2017 = 14
	majorVersion2022 = 16
)

// Values of the server property EngineEdition.
const (
	engineEditionAzureSQLDatabase        = 5
	engineEditionAzureSQLManagedInstance = 8
)

// ServerInfo is the server information needed to select diagnostic SQL and permissions.
type ServerInfo struct {
	MajorVersion            int // zero when the version cannot be parsed
	AzureSQLDatabase        bool
	AzureSQLManagedInstance bool
}

// NewServerInfo interprets the server properties ProductVersion, like "16.0.4175.1", and EngineEdition.
func NewServerInfo(version string, edition int) ServerInfo {
	major, _, _ := strings.Cut(version, ".")
	info := ServerInfo{
		AzureSQLDatabase:        edition == engineEditionAzureSQLDatabase,
		AzureSQLManagedInstance: edition == engineEditionAzureSQLManagedInstance,
	}
	if n, err := strconv.Atoi(major); err == nil {
		info.MajorVersion = n
	}
	return info
}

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
