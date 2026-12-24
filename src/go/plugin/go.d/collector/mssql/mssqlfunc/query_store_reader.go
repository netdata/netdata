// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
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

var errQueryStoreNotSupported = errors.New("this server has no Query Store: it needs SQL Server 2016 or later")

// Reasons why the data of a database is missing. The names of the databases follow.
const (
	missingNotOnline  = "No data from databases that are not online"
	missingSingleUser = "No data from databases in single-user mode that the monitoring login cannot open"
	missingPermission = "Cannot read Query Store. Check the monitoring login's database access and permissions"
	missingReplica    = "No data from databases on an availability replica that does not allow reads"
	missingTurnedOff  = "Query Store is off"
)

// queryStoreDatabaseStates lists the user databases, also those that cannot be read.
// READPAST leaves out a database that is being created. Without it the read waits until CREATE DATABASE ends.
const queryStoreDatabaseStates = `
SELECT name,
  CASE WHEN state_desc = 'ONLINE' THEN 1 ELSE 0 END AS online,
  CASE WHEN user_access_desc = 'SINGLE_USER' AND HAS_DBACCESS(name) = 0 THEN 1 ELSE 0 END AS in_use,
  COALESCE(is_query_store_on, 0) AS is_on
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
	off       []string // databases with Query Store off
}

func newQueryStoreReader(ctx context.Context, store *queryStore) (*queryStoreReader, error) {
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
		name, err := store.sampleDatabase(ctx)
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

	rows, err := store.deps.DB().QueryContext(ctx, queryStoreDatabaseStates)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var online, inUse, on bool
		if err := rows.Scan(&name, &online, &inUse, &on); err != nil {
			return nil, err
		}
		switch {
		case !on:
			r.off = append(r.off, name)
		case !online:
			r.missing.add(missingNotOnline, name)
		case inUse:
			r.missing.add(missingSingleUser, name)
		default:
			r.databases = append(r.databases, queryStoreDatabase{
				name:   name,
				prefix: databasePrefix(name),
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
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

// offText names the databases whose plans Netdata cannot show because their Query Store is off.
func (r *queryStoreReader) offText() string {
	const most = 20
	if len(r.off) == 0 {
		return ""
	}
	names := strings.Join(r.off[:min(len(r.off), most)], ", ")
	if len(r.off) > most {
		names += fmt.Sprintf(" and %d more", len(r.off)-most)
	}
	return "There are no plans from databases where Query Store is off: " + names + "."
}

// drop continues without a database whose read failed with err. It returns an error when the request cannot continue:
// err itself when it is not about the database, or an unreadableError when no database is left.
func (r *queryStoreReader) drop(ctx context.Context, db queryStoreDatabase, err error) error {
	reason := missingReason(ctx, err)
	if reason == "" {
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

// missingData groups databases by the reason why data is missing, in the order of the first occurrence.
type missingData []missingDatabases

type missingDatabases struct {
	reason string
	names  []string
}

func (m *missingData) add(reason, database string) {
	i := slices.IndexFunc(*m, func(d missingDatabases) bool { return d.reason == reason })
	if i < 0 {
		i = len(*m)
		*m = append(*m, missingDatabases{
			reason: reason,
		})
	}
	(*m)[i].names = append((*m)[i].names, database)
}

// Keep each notice within the query cell budget. Split only between names,
// repeating the reason so each row is meaningful on its own.
func (m missingData) texts() []string {
	var texts []string
	for _, d := range m {
		// A server error message may itself be longer than a query cell.
		longest := 0
		for _, name := range d.names {
			longest = max(longest, len(name))
		}
		reason := strmutil.TruncateText(d.reason, maxQueryTextLength-len(": ")-longest)
		var line strings.Builder
		for _, name := range d.names {
			if line.Len() > 0 && line.Len()+len(", ")+len(name) > maxQueryTextLength {
				texts = append(texts, line.String())
				line.Reset()
			}
			if line.Len() == 0 {
				line.WriteString(reason)
				line.WriteString(": ")
			} else {
				line.WriteString(", ")
			}
			line.WriteString(name)
		}
		texts = append(texts, line.String())
	}
	return texts
}

// unreadableError tells why none of the databases with Query Store on can be read.
type unreadableError struct {
	missing missingData
}

func (e *unreadableError) Error() string {
	return strings.Join(e.missing.texts(), ". ")
}

// deniesAccess reports whether a grant or a database user would make some database readable.
func (e *unreadableError) deniesAccess() bool {
	return slices.ContainsFunc(e.missing, func(d missingDatabases) bool { return d.reason == missingPermission })
}

// missingReason tells why one database cannot be read. It is empty when the error is not about the database, but about
// the request or the connection.
func missingReason(ctx context.Context, err error) string {
	var sqlErr mssqlDriver.Error
	if ctx.Err() != nil || !errors.As(err, &sqlErr) {
		return ""
	}
	switch sqlErr.Number {
	case 922, 927, 942, 945, 952, 954, 955:
		return missingNotOnline
	case 924:
		return missingSingleUser
	case 976, 978, 979, 982, 983:
		return missingReplica
	}
	if isPermissionError(err) {
		return missingPermission
	}
	return fmt.Sprintf("No data from databases that failed with %q", sqlErr.Message)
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
	method string,
	timeout mssqlFunctionTimeout,
	err error,
) *funcapi.FunctionResponse {
	if response := timeout.contextError(ctx, err); response != nil {
		return response
	}
	var unreadable *unreadableError
	switch {
	case errors.Is(err, errQueryStoreNotSupported):
		return funcapi.UnavailableResponse(err.Error())
	case errors.Is(err, errQueryStoreNotEnabled):
		return funcapi.UnavailableResponse(
			err.Error() + ". Turn it on with: ALTER DATABASE [YourDatabaseName] SET QUERY_STORE = ON;",
		)
	case errors.As(err, &unreadable):
		if !unreadable.deniesAccess() {
			return funcapi.UnavailableResponse(unreadable.Error())
		}
		return r.queryStorePermissionError(method, unreadable.Error())
	case isPermissionError(err):
		return r.queryStorePermissionError(method, missingPermission)
	default:
		return funcapi.ErrorResponse(500, "failed to read Query Store: %v", err)
	}
}

func (r *router) queryStorePermissionError(method, reason string) *funcapi.FunctionResponse {
	return funcapi.ErrorResponse(403, "%s requires %s. %s", method, r.serverStatePermission(), reason)
}
