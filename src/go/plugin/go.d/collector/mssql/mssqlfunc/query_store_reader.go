// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	mssqlDriver "github.com/microsoft/go-mssqldb"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

var (
	errQueryStoreNotSupported = errors.New("this server has no Query Store: it needs SQL Server 2016 or later")
	// errStatementGone means that Query Store does not have the query. It may never have had it.
	errStatementGone = errors.New("Query Store does not have this query, or not anymore")
	errPlanGone      = errors.New("Query Store does not have this plan of the query, or not anymore")
)

// missingReason tells why the data of databases is missing. It is comparable, so that it can group them.
type missingReason struct {
	text    string // has a mark where the names belong, or none when they do not matter
	refused bool   // a permission would make the databases readable
}

// Delimit placeholders so a substituted principal name can contain literal braces.
const (
	namesMark     = "\x00names\x00"     // "Billing and Shop"
	databasesMark = "\x00databases\x00" // "the databases Billing and Shop"
	thereMark     = "\x00there\x00"     // "each of them"
)

var (
	missingNotOnline = missingReason{
		text: "No data from databases that are not online: " + namesMark,
	}
	missingReserved = missingReason{
		text: "No data from databases in single-user or restricted-user mode that the monitoring login cannot open: " +
			namesMark,
	}
	missingReplica = missingReason{
		text: "No data from databases on an availability replica that does not allow reads: " + namesMark,
	}
	missingTurnedOff = missingReason{
		text: "Query Store is off: " + namesMark,
	}
)

// of returns the text for these databases.
func (r missingReason) of(names ...string) string {
	databases, there := "the database ", "that database"
	if len(names) > 1 {
		databases, there = "the databases ", "each of them"
	}
	list := joinNames(names)
	return strings.NewReplacer(
		namesMark, list,
		databasesMark, databases+list,
		thereMark, there,
	).Replace(r.text)
}

type databaseState struct {
	name, login                             string
	online, reserved, onReplica, on, closed bool
	lacks                                   sql.NullString
	hasServerPermission, connectsToAny      bool
}

// queryStoreDatabaseStates lists the user databases, also those that cannot be read.
//
// It asks for the rights of the login first, because SQL Server records every read that it refuses as an error.
// HAS_DBACCESS is also 0 for everybody on an availability replica that does not allow reads or that is changing its role.
// SQL Server 2022 needs less than VIEW DATABASE STATE. Before that, the answer for the smaller permission is NULL.
// READPAST leaves out a database that is being created. Without it the read waits until CREATE DATABASE ends.
const queryStoreDatabaseStates = `
SELECT name,
  CASE WHEN state_desc = 'ONLINE' THEN 1 ELSE 0 END AS online,
  CASE WHEN user_access_desc <> 'MULTI_USER' THEN 1 ELSE 0 END AS is_reserved,
  CASE WHEN replica_id IS NOT NULL THEN 1 ELSE 0 END AS on_replica,
  COALESCE(is_query_store_on, 0) AS is_on,
  CASE WHEN HAS_DBACCESS(name) = 0 THEN 1 ELSE 0 END AS is_closed,
  CASE WHEN is_query_store_on = 1 AND state_desc = 'ONLINE' AND HAS_DBACCESS(name) = 1
    THEN CASE
      WHEN COALESCE(
        HAS_PERMS_BY_NAME(QUOTENAME(name), N'DATABASE', N'VIEW DATABASE PERFORMANCE STATE'),
        HAS_PERMS_BY_NAME(QUOTENAME(name), N'DATABASE', N'VIEW DATABASE STATE')
      ) <> 0 THEN NULL
      WHEN HAS_PERMS_BY_NAME(QUOTENAME(name), N'DATABASE', N'VIEW DATABASE STATE') = 0 THEN N'VIEW DATABASE STATE'
      ELSE N'VIEW DATABASE PERFORMANCE STATE'
    END
  END AS lacks,
  ORIGINAL_LOGIN() AS login,
  COALESCE(HAS_PERMS_BY_NAME(NULL, NULL, @serverPermission), 1) AS has_server_permission,
  COALESCE(HAS_PERMS_BY_NAME(NULL, NULL, N'CONNECT ANY DATABASE'), 0) AS connects_to_any
FROM sys.databases WITH (READPAST)
WHERE name NOT IN ('master', 'tempdb', 'model', 'msdb')
ORDER BY name;
`

// queryStoreIDBatch is the most query or plan IDs in one statement. One batch is enough for the default limits. Larger
// limits still stay below the 2100 parameters that SQL Server allows, even with one parameter per ID.
const queryStoreIDBatch = 500

// queryStoreIDParams returns the parameters of a statement that looks for a batch of IDs. The text of the statement
// depends only on the size of the batch, so SQL Server can use the compiled statement again.
func queryStoreIDParams(batch []int64) (params string, args []any) {
	names := make([]string, len(batch))
	args = make([]any, len(batch))
	for i, id := range batch {
		names[i] = "@p" + strconv.Itoa(i+1)
		args[i] = id
	}
	return strings.Join(names, ","), args
}

type queryStoreDatabase struct {
	name   string
	prefix string // precedes the schema of its objects
}

// queryStoreReader is the part of a request that reads Query Store in the user databases of the server. It reads them
// one after the other, so that one which cannot be read does not hide the others.
type queryStoreReader struct {
	store     *queryStore
	databases []queryStoreDatabase // that can be read, as far as known
	missing   missingData
	noAccess  missingReason // for databases that the login cannot open
	off       []string      // databases with Query Store off
}

// newQueryStoreReader returns a reader for a Function with this name in the dashboard.
func newQueryStoreReader(ctx context.Context, store *queryStore, function string, selected *queryStoreStatement) (*queryStoreReader, error) {
	supported, err := store.supported(ctx)
	if err != nil {
		return nil, err
	}
	if !supported {
		return nil, errQueryStoreNotSupported
	}
	r := &queryStoreReader{
		store: store,
	}
	if store.deps.ServerInfo().AzureSQLDatabase {
		name, err := store.azureDatabase(ctx)
		if err != nil {
			return nil, err
		}
		r.databases = []queryStoreDatabase{
			{
				name: name,
			},
		}
		return r, nil
	}

	serverPermission := store.deps.ServerInfo().serverStatePermission()
	states, err := readDatabaseStates(ctx, store.deps.DB(), serverPermission)
	if err != nil {
		return nil, err
	}
	// The monitoring login and its server grants are common to the whole result.
	if len(states) > 0 {
		first := states[0]
		r.noAccess = missingDatabaseAccess(first.login, function)
		if first.connectsToAny {
			r.noAccess = restrictedConnect(first.login)
		}
	}
	for _, d := range states {
		switch {
		case !d.on:
			r.off = append(r.off, d.name)
		case !d.online:
			r.missing.add(missingNotOnline, d.name)
		case d.closed && d.reserved:
			r.missing.add(missingReserved, d.name)
		case d.closed && d.onReplica:
			r.missing.add(closedOnReplica(d.login, d.connectsToAny), d.name)
		case d.closed:
			r.missing.add(r.noAccess, d.name)
		case d.lacks.Valid && !d.hasServerPermission:
			r.missing.add(missingReason{
				text:    "No data from " + databasesMark + ". " + missingServerPermission(d.login, serverPermission),
				refused: true,
			}, d.name)
		case d.lacks.Valid:
			// A selected plan must not wait for permission probes on other databases.
			if selected != nil && selected.database != d.name {
				r.missing.add(d.missingPermission(), d.name)
				continue
			}
			reason, err := d.denial(ctx, store.deps.DB())
			if err != nil {
				return nil, err
			}
			r.missing.add(reason, d.name)
		default:
			r.databases = append(r.databases, queryStoreDatabase{name: d.name, prefix: databasePrefix(d.name)})
		}
	}
	// A saved link describes one database. Its absence, disabled store or denial
	// takes precedence over failures in the rest of the catalog.
	if selected != nil {
		if _, err := r.database(selected.database); err != nil {
			return nil, err
		}
	}
	switch {
	case len(r.databases) > 0:
		return r, nil
	case len(r.missing) > 0:
		return nil, &unreadableError{
			missing: r.missing,
		}
	default:
		return nil, errQueryStoreNotEnabled
	}
}

// Finish the catalog read before looking up a database user on the single-connection pool.
func readDatabaseStates(ctx context.Context, db Queryer, serverPermission string) ([]databaseState, error) {
	rows, err := db.QueryContext(ctx, queryStoreDatabaseStates, sql.Named("serverPermission", serverPermission))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var states []databaseState
	for rows.Next() {
		var d databaseState
		if err := rows.Scan(&d.name, &d.online, &d.reserved, &d.onReplica, &d.on, &d.closed, &d.lacks, &d.login, &d.hasServerPermission, &d.connectsToAny); err != nil {
			return nil, err
		}
		states = append(states, d)
	}
	return states, rows.Err()
}

// offText names the databases whose queries are missing because their Query Store is off. It belongs into the help text
// and not into a warning row, because it is a setting and not a failed read.
func (r *queryStoreReader) offText() string {
	const most = 20
	if len(r.off) == 0 {
		return ""
	}
	names := strings.Join(r.off[:min(len(r.off), most)], ", ")
	if len(r.off) > most {
		names += fmt.Sprintf(" and %d more", len(r.off)-most)
	}
	return "No data from databases where Query Store is off: " + names + "."
}

// database returns the database of a requested query.
func (r *queryStoreReader) database(name string) (queryStoreDatabase, error) {
	if i := slices.IndexFunc(r.databases, func(d queryStoreDatabase) bool { return d.name == name }); i >= 0 {
		return r.databases[i], nil
	}
	for _, d := range r.missing {
		if slices.Contains(d.names, name) {
			return queryStoreDatabase{}, missingDatabase(d.reason, name)
		}
	}
	if slices.Contains(r.off, name) {
		return queryStoreDatabase{}, missingDatabase(missingTurnedOff, name)
	}
	return queryStoreDatabase{}, errStatementGone
}

func missingDatabase(reason missingReason, database string) *unreadableError {
	var missing missingData
	missing.add(reason, database)
	return &unreadableError{
		missing: missing,
	}
}

// drop continues without a database whose read failed with err. It returns an error when the request cannot continue:
// err itself when it is not about the database, or an unreadableError when no database is left.
func (r *queryStoreReader) drop(ctx context.Context, db queryStoreDatabase, err error) error {
	reason, ok := r.reasonOf(ctx, err)
	if !ok {
		return err
	}
	r.missing.add(reason, db.name)
	r.databases = slices.DeleteFunc(r.databases, func(d queryStoreDatabase) bool { return d == db })
	if len(r.databases) == 0 {
		return &unreadableError{
			missing: r.missing,
		}
	}
	return nil
}

// reasonOf tells why one database cannot be read. It is false when the error is not about the database, but about the
// request or the connection.
func (r *queryStoreReader) reasonOf(ctx context.Context, err error) (missingReason, bool) {
	sqlErr, ok := errors.AsType[mssqlDriver.Error](err)
	if ctx.Err() != nil || !ok {
		return missingReason{}, false
	}
	switch sqlErr.Number {
	case 916:
		return r.noAccess, true
	case 922, 927, 942, 945, 952, 954, 955:
		return missingNotOnline, true
	case 924:
		return missingReserved, true
	case 976, 978, 979, 982, 983:
		return missingReplica, true
	}
	const longest = maxQueryTextLength / 2 // leaves room for the names
	return missingReason{
		text: fmt.Sprintf(
			"No data from databases that failed with %q: %s",
			strmutil.TruncateText(sqlErr.Message, longest),
			namesMark,
		),
		refused: isPermissionError(err),
	}, true
}

// missingData groups databases by the reason why data is missing, in the order of the first occurrence.
type missingData []missingDatabases

type missingDatabases struct {
	reason missingReason
	names  []string
}

func (m *missingData) add(reason missingReason, database string) {
	i := slices.IndexFunc(*m, func(d missingDatabases) bool { return d.reason == reason })
	if i < 0 {
		i = len(*m)
		*m = append(*m, missingDatabases{
			reason: reason,
		})
	}
	(*m)[i].names = append((*m)[i].names, database)
}

// texts returns one text per reason. A text that would not fit into a query cell is split between names, and each part
// has the reason, so that it can be read on its own.
func (m missingData) texts() []string {
	var texts []string
	for _, d := range m {
		const separator = len(" and ")
		reason := len(d.reason.text) + len("the databases ")
		first, size := 0, reason
		for i, name := range d.names {
			if i > first && size+len(name)+separator > maxQueryTextLength {
				texts = append(texts, d.reason.of(d.names[first:i]...))
				first, size = i, reason
			}
			size += len(name) + separator
		}
		texts = append(texts, d.reason.of(d.names[first:]...))
	}
	return slices.Compact(texts)
}

// unreadableError tells why none of the databases with Query Store on can be read.
type unreadableError struct {
	missing missingData
}

func (e *unreadableError) refused() bool {
	return slices.ContainsFunc(e.missing, func(d missingDatabases) bool { return d.reason.refused })
}

func (e *unreadableError) Error() string {
	var text strings.Builder
	for _, reason := range e.missing.texts() {
		if text.Len() > 0 {
			text.WriteString(" ")
		}
		text.WriteString(reason)
		if !strings.HasSuffix(reason, ";") && !strings.HasSuffix(reason, ".") {
			text.WriteString(".")
		}
	}
	return text.String()
}

// requestedTimeRange returns the timeframe of a request. Without before it ends now, and without after it is as long
// as defaultRange.
func requestedTimeRange(
	params funcapi.RawParams,
	now time.Time,
	defaultRange time.Duration,
) (after, before time.Time, err error) {
	requestedAfter, requestedBefore, err := params.TimeRange(now)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	before = now
	if requestedBefore != nil {
		before = time.Unix(*requestedBefore, 0)
	}
	after = before.Add(-defaultRange)
	if requestedAfter != nil {
		after = time.Unix(*requestedAfter, 0)
	}
	if after.After(before) {
		return time.Time{}, time.Time{}, errors.New("after must not be in the future")
	}
	return after, before, nil
}

// queryStoreErrorResponse is the answer of a Function that reads Query Store with a queryStoreReader.
func (r *router) queryStoreErrorResponse(
	ctx context.Context,
	timeout mssqlFunctionTimeout,
	err error,
) *funcapi.FunctionResponse {
	if response := timeout.contextError(ctx, err); response != nil {
		return response
	}
	var unreadable *unreadableError
	switch {
	case errors.Is(err, errStatementGone), errors.Is(err, errPlanGone):
		return funcapi.ErrorResponse(404, "%s", err)
	case errors.Is(err, errQueryStoreNotSupported):
		return funcapi.UnavailableResponse(err.Error())
	case errors.Is(err, errQueryStoreNotEnabled):
		return funcapi.UnavailableResponse(
			err.Error() + ". Turn it on with: ALTER DATABASE [YourDatabaseName] SET QUERY_STORE = ON;",
		)
	case errors.As(err, &unreadable):
		if !unreadable.refused() {
			return funcapi.UnavailableResponse(unreadable.Error())
		}
		return funcapi.ErrorResponse(403, "%s", unreadable)
	case isPermissionError(err):
		server := r.deps.ServerInfo()
		return timeout.refusedResponse(ctx, r.deps.DB(), server, server.serverStatePermission(), err)
	default:
		return funcapi.ErrorResponse(500, "failed to read Query Store: %v", err)
	}
}
