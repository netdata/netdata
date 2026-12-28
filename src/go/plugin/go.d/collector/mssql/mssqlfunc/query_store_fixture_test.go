// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"regexp"

	"github.com/DATA-DOG/go-sqlmock"
	mssqlDriver "github.com/microsoft/go-mssqldb"
)

var (
	errPermissionDenied = mssqlDriver.Error{
		Number:  297,
		Message: "The user does not have permission to perform this action.",
	}
	errReplica = mssqlDriver.Error{
		Number:  976,
		Message: "The target database, 'x', is participating in an availability group",
	}
	errNoUser = mssqlDriver.Error{
		Number:  916,
		Message: `The server principal "netdata" is not able to access the database "x" under the current security context.`,
	}
)

// databaseRow is a database in the answer to queryStoreDatabaseStates. By default Netdata can read it.
type databaseRow struct {
	name                 string
	offline, off, closed bool
	reserved             bool   // in single-user or restricted-user mode
	onReplica            bool   // in an availability group
	lacks                string // a permission
	noServerPermission   bool
	connectsToAny        bool // the login may connect to every database
}

func databaseRows(databases ...databaseRow) *sqlmock.Rows {
	rows := sqlmock.NewRows(
		[]string{
			"name", "online", "is_reserved", "on_replica", "is_on", "is_closed", "lacks", "login", "has_server_permission",
			"connects_to_any",
		},
	)
	for _, d := range databases {
		var lacks any
		if d.lacks != "" {
			lacks = d.lacks
		}
		rows.AddRow(
			d.name, !d.offline, d.reserved, d.onReplica, !d.off, d.closed, lacks, "monitoring", !d.noServerPermission,
			d.connectsToAny,
		)
	}
	return rows
}

// expectQueryHistoryDatabases expects the reads that find databases, which are online and free.
func expectQueryHistoryDatabases(mock sqlmock.Sqlmock, names ...string) {
	expectQueryStoreDatabases(mock, names, nil)
}

// expectQueryStoreDatabases is expectQueryHistoryDatabases with databases where Query Store is off.
func expectQueryStoreDatabases(mock sqlmock.Sqlmock, on, off []string) {
	mock.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	var databases []databaseRow
	for _, name := range on {
		databases = append(databases, databaseRow{
			name: name,
		})
	}
	for _, name := range off {
		databases = append(databases, databaseRow{
			name: name,
			off:  true,
		})
	}
	mock.ExpectQuery(`HAS_DBACCESS\(name\) = 0`).WillReturnRows(databaseRows(databases...))
}

// expectQueryStoreActivity expects the question whether the database ran a query in the timeframe.
func expectQueryStoreActivity(mock sqlmock.Sqlmock, database string, active bool) *sqlmock.ExpectedQuery {
	return mock.ExpectQuery(
		"EXISTS .+ FROM " + regexp.QuoteMeta(databasePrefix(database)) + "sys.query_store_runtime_stats WHERE last_execution_time >= @after",
	).WillReturnRows(sqlmock.NewRows([]string{"active"}).AddRow(active))
}

// expectQueryHistoryColumns expects the reads that find the columns, on a server with wait statistics.
func expectQueryHistoryColumns(mock sqlmock.Sqlmock, columns ...string) {
	mock.ExpectQuery("query_store_wait_stats").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery("SELECT TOP 0").WillReturnRows(sqlmock.NewRows(columns))
}
