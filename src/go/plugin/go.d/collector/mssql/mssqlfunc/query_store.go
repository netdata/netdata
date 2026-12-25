// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// errQueryStoreNotEnabled marks a configuration state, not a failure: the server supports
// Query Store but no user database has it turned on.
var errQueryStoreNotEnabled = errors.New("Query Store is not enabled on any user database that the monitoring login can read")

// sqlUnixEpoch has no quotes, so it also fits into the statement that is built as a string.
const sqlUnixEpoch = "DATETIMEOFFSETFROMPARTS(1970, 1, 1, 0, 0, 0, 0, 0, 0, 7)"

// queryStore reads Query Store across the user databases of the instance.
// What the server supports does not change while it is connected, so it is probed once. Each
// probe has its own lock so they cannot block each other on the database round trip.
type queryStore struct {
	deps Deps

	supportedMu     sync.RWMutex
	cachedSupported *bool // nil until the capability probe has run
	columnsMu       sync.RWMutex
	cachedColumns   map[string]bool
	waitsMu         sync.RWMutex
	cachedWaits     *bool // nil until the capability probe has run
}

func newQueryStore(deps Deps) *queryStore {
	return &queryStore{
		deps: deps,
	}
}

// queryQueryStoreSupported reports whether this instance exposes Query Store.
// sys.databases.is_query_store_on arrived in SQL Server 2016 (13.x). Probing for the
// column rather than comparing ProductVersion keeps Azure SQL Database working: it
// reports version 12.x yet is newer than SQL Server 2016 and does support Query Store.
const queryQueryStoreSupported = `
SELECT COUNT(*)
FROM sys.all_columns AS c
INNER JOIN sys.all_objects AS o ON o.object_id = c.object_id
WHERE o.name = 'databases'
  AND o.schema_id = SCHEMA_ID('sys')
  AND c.name = 'is_query_store_on';
`

// supported reports whether this instance exposes Query Store.
//
// It deliberately does NOT compare ProductVersion: Azure SQL Database reports 12.x while
// being newer than SQL Server 2016, so a "major < 13" test would wrongly report it as
// unsupported. Probing the catalog is version-proof, and it also fails closed on servers
// whose version string cannot be parsed.
func (s *queryStore) supported(ctx context.Context) (bool, error) {
	if s.deps.ServerInfo().AzureSQLDatabase {
		return true, nil
	}

	s.supportedMu.RLock()
	cached := s.cachedSupported
	s.supportedMu.RUnlock()
	if cached != nil {
		return *cached, nil
	}

	var count int
	if err := s.deps.DB().QueryRowContext(ctx, queryQueryStoreSupported).Scan(&count); err != nil {
		return false, err
	}

	supported := count > 0
	s.supportedMu.Lock()
	defer s.supportedMu.Unlock()
	if s.cachedSupported == nil {
		s.cachedSupported = &supported
	}
	return *s.cachedSupported, nil
}

// azureDatabase returns the name of the database that Netdata is connected to, or errQueryStoreNotEnabled. Azure SQL
// Database lets a connection read only its own database.
func (s *queryStore) azureDatabase(ctx context.Context) (string, error) {
	const query = `
SELECT DB_NAME()
FROM sys.database_query_store_options
WHERE actual_state IN (1, 2, 4);
`
	var name string
	err := s.deps.DB().QueryRowContext(ctx, query).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errQueryStoreNotEnabled
	}
	return name, err
}

// databaseColumns returns the lower-case column names of sys.query_store_runtime_stats in the database of prefix.
func (s *queryStore) databaseColumns(ctx context.Context, prefix string) (map[string]bool, error) {
	s.columnsMu.RLock()
	cached := s.cachedColumns
	s.columnsMu.RUnlock()
	if cached != nil {
		return cached, nil
	}

	query := fmt.Sprintf("SELECT TOP 0 * FROM %ssys.query_store_runtime_stats", prefix)
	rows, err := s.deps.DB().QueryContext(ctx, query)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	defer rows.Close()

	names, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("failed to get column names: %w", err)
	}
	if len(names) == 0 {
		return nil, errors.New("no columns found in sys.query_store_runtime_stats")
	}
	columns := make(map[string]bool, len(names))
	for _, name := range names {
		columns[strings.ToLower(name)] = true
	}

	s.columnsMu.Lock()
	defer s.columnsMu.Unlock()
	if s.cachedColumns == nil {
		s.cachedColumns = columns
	}
	return s.cachedColumns, nil
}

// queryQueryStoreHasWaits reports whether this instance records the waits of queries in Query Store.
const queryQueryStoreHasWaits = `
SELECT COUNT(*)
FROM sys.all_objects
WHERE name = 'query_store_wait_stats'
  AND schema_id = SCHEMA_ID('sys');
`

// hasWaits reports whether this instance has sys.query_store_wait_stats, which SQL Server 2017 added.
func (s *queryStore) hasWaits(ctx context.Context) (bool, error) {
	s.waitsMu.RLock()
	cached := s.cachedWaits
	s.waitsMu.RUnlock()
	if cached != nil {
		return *cached, nil
	}

	var count int
	if err := s.deps.DB().QueryRowContext(ctx, queryQueryStoreHasWaits).Scan(&count); err != nil {
		return false, err
	}

	hasWaits := count > 0
	s.waitsMu.Lock()
	defer s.waitsMu.Unlock()
	if s.cachedWaits == nil {
		s.cachedWaits = &hasWaits
	}
	return *s.cachedWaits, nil
}

// unixMilliseconds converts a DATETIMEOFFSET expression.
func unixMilliseconds(expression string) string {
	return fmt.Sprintf("DATEDIFF_BIG(MILLISECOND, %s, %s)", sqlUnixEpoch, expression)
}

// databasePrefix returns what precedes the schema of an object in another database.
func databasePrefix(name string) string {
	return quoteName(name) + "."
}

func quoteName(name string) string {
	return "[" + strings.ReplaceAll(name, "]", "]]") + "]"
}
