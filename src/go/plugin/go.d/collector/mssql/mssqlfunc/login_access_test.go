// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

func TestQueryStoreAccess(t *testing.T) {
	const noDatabaseAccess = "Query History reads its data inside each database. Check for DENY CONNECT first. If the login needs access, run as an administrator: " +
		"GRANT CONNECT ANY DATABASE TO [monitoring]; or for a new user in each database: CREATE USER [monitoring] FOR LOGIN [monitoring];"
	const noServerPermission = "The login monitoring does not have the permission VIEW SERVER STATE. " +
		"Run as an administrator: GRANT VIEW SERVER STATE TO [monitoring];"

	for name, tc := range map[string]struct {
		databases  []databaseRow
		wantStatus int
		want       string
	}{
		"no access to a database": {
			databases:  []databaseRow{{name: "Shop", closed: true}},
			wantStatus: 403,
			want:       "The login monitoring has no access to the database Shop. " + noDatabaseAccess,
		},
		"no access to databases": {
			databases:  []databaseRow{{name: "Billing", closed: true}, {name: "HR", closed: true}, {name: "Shop", closed: true}},
			wantStatus: 403,
			want:       "The login monitoring has no access to the databases Billing, HR and Shop. " + noDatabaseAccess,
		},
		"no permission on the server": {
			databases: []databaseRow{
				{name: "Billing", lacks: "VIEW DATABASE STATE", noServerPermission: true},
				{name: "Shop", lacks: "VIEW DATABASE STATE", noServerPermission: true},
			},
			wantStatus: 403,
			want:       "No data from the databases Billing and Shop. " + noServerPermission,
		},
		"no right at all": {
			databases: []databaseRow{
				{name: "Billing", closed: true, noServerPermission: true},
				{name: "Shop", lacks: "VIEW DATABASE STATE", noServerPermission: true},
			},
			wantStatus: 403,
			want: "The login monitoring has no access to the database Billing. " + noDatabaseAccess + " " +
				"No data from the database Shop. " + noServerPermission,
		},
		"denied in a database": {
			databases:  []databaseRow{{name: "Shop", lacks: "VIEW DATABASE STATE"}},
			wantStatus: 403,
			want: "The login monitoring is denied VIEW DATABASE STATE in Shop. " +
				"Run in that database as an administrator: GRANT VIEW DATABASE STATE TO [monitoring];",
		},
		"denied in databases": {
			databases: []databaseRow{
				{name: "Billing", lacks: "VIEW DATABASE PERFORMANCE STATE"},
				{name: "Shop", lacks: "VIEW DATABASE PERFORMANCE STATE"},
			},
			wantStatus: 403,
			want: "The login monitoring is denied VIEW DATABASE PERFORMANCE STATE in Billing and Shop. " +
				"Run in each of them as an administrator: GRANT VIEW DATABASE PERFORMANCE STATE TO [monitoring];",
		},
		"one reason is no permission": {
			databases:  []databaseRow{{name: "Archive", offline: true}, {name: "Shop", closed: true}},
			wantStatus: 403,
			want: "No data from databases that are not online: Archive. " +
				"The login monitoring has no access to the database Shop. " + noDatabaseAccess,
		},
		"an availability replica": {
			databases:  []databaseRow{{name: "Billing", closed: true, onReplica: true}, {name: "Shop", closed: true, onReplica: true}},
			wantStatus: 403,
			want: "No data from databases on an availability replica: Billing and Shop. " +
				"Check whether the replica allows reads and whether the login monitoring has a DENY CONNECT. " +
				"If the login needs access, run as an administrator: GRANT CONNECT ANY DATABASE TO [monitoring];",
		},
		"an availability replica refuses a login that may connect to every database": {
			databases:  []databaseRow{{name: "Shop", closed: true, onReplica: true, connectsToAny: true}},
			wantStatus: 503,
			want:       "No data from databases on an availability replica: Shop. Check whether the replica allows reads and whether the login monitoring has a DENY CONNECT.",
		},
		// A grant does not open it.
		"restricted-user mode": {
			databases:  []databaseRow{{name: "Shop", closed: true, reserved: true}},
			wantStatus: 503,
			want: "No data from databases in single-user or restricted-user mode that the monitoring login cannot open: " +
				"Shop.",
		},
		"Query Store is off in the closed database": {
			databases:  []databaseRow{{name: "Shop", closed: true, off: true}},
			wantStatus: 503,
			want: "Query Store is not enabled on any user database that the monitoring login can read. " +
				"Turn it on with: ALTER DATABASE [YourDatabaseName] SET QUERY_STORE = ON;",
		},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			mock.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
			mock.ExpectQuery("HAS_DBACCESS").WillReturnRows(databaseRows(tc.databases...))
			for _, d := range tc.databases {
				if d.lacks != "" && !d.noServerPermission {
					mock.ExpectQuery("sys.database_principals").WithArgs(d.lacks).WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("monitoring"))
				}
			}

			response := callQueryHistory(t.Context(), db, QueryHistoryConfig{}, funcapi.RawMethodRequest{})

			assert.Equal(t, tc.wantStatus, response.Status)
			assert.Equal(t, tc.want, response.Message)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestDatabaseDenial_NoDirectUserGrant(t *testing.T) {
	for name, err := range map[string]error{"role or inherited denial": nil, "principal lookup failed": errors.New("connection lost")} {
		t.Run(name, func(t *testing.T) {
			db, mock, openErr := sqlmock.New()
			require.NoError(t, openErr)
			defer db.Close()
			db.SetMaxOpenConns(1)
			mock.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
			mock.ExpectQuery("HAS_DBACCESS").WillReturnRows(databaseRows(databaseRow{name: "shop", lacks: "VIEW DATABASE STATE"}))
			lookup := mock.ExpectQuery("sys.database_principals")
			if err == nil {
				lookup.WillReturnRows(sqlmock.NewRows([]string{"name"}))
			} else {
				lookup.WillReturnError(err)
			}
			response := callQueryHistory(t.Context(), db, QueryHistoryConfig{}, funcapi.RawMethodRequest{})
			require.Equal(t, 403, response.Status, response.Message)
			assert.Contains(t, response.Message, "VIEW DATABASE STATE in shop")
			assert.Contains(t, response.Message, "roles")
			assert.NotContains(t, response.Message, "GRANT")
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestSelectedStatement_DatabaseStatus(t *testing.T) {
	for _, method := range []string{queryPlanMethodID, planHistoryMethodID} {
		t.Run(method, func(t *testing.T) {
			for name, want := range map[string]int{"gone": 404, "off": 503, "denied": 403} {
				t.Run(name, func(t *testing.T) {
					db, mock, err := sqlmock.New()
					require.NoError(t, err)
					defer db.Close()
					mock.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
					mock.ExpectQuery("HAS_DBACCESS").WillReturnRows(databaseRows(
						databaseRow{name: "unrelated", closed: true},
						databaseRow{name: "other", lacks: "VIEW DATABASE STATE"},
						databaseRow{name: "off", off: true},
						databaseRow{name: "denied", closed: true},
					))
					response := newTestRouter(db).HandleRaw(t.Context(), funcapi.RawMethodRequest{
						Method: method, Args: []string{"statement:" + statementID(name, 7)},
					})
					assert.Equal(t, want, response.Status, response.Message)
					assert.NotContains(t, response.Message, "unrelated")
					require.NoError(t, mock.ExpectationsWereMet())
				})
			}
		})
	}
}

func TestPermissionProbe_Context(t *testing.T) {
	for name, want := range map[string]int{"deadline": 504, "cancellation": 499} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				require.NoError(t, err)
				defer db.Close()
				mock.ExpectQuery("dm_os_waiting_tasks").WillReturnError(errPermissionDenied)
				mock.ExpectQuery("ORIGINAL_LOGIN").WillDelayFor(time.Second).WillReturnRows(sqlmock.NewRows([]string{"login", "granted"}).AddRow("monitoring", 1))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if want == 499 {
					time.AfterFunc(time.Millisecond, cancel)
				}
				response := callRunningQueries(ctx, &testDeps{db: db}, RunningQueriesConfig{Timeout: confopt.Duration(50 * time.Millisecond)}, "")
				assert.Equal(t, want, response.Status, response.Message)
				require.NoError(t, mock.ExpectationsWereMet())
			})
		})
	}
}

func expectMissingServerPermission(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("ORIGINAL_LOGIN").WithArgs("VIEW SERVER PERFORMANCE STATE").
		WillReturnRows(sqlmock.NewRows([]string{"login", "granted"}).AddRow("monitoring", false))
}

func TestRefusedResponse(t *testing.T) {
	azure := ServerInfo{
		MajorVersion:     12,
		AzureSQLDatabase: true,
	}
	permission := func(login string, granted int) func(sqlmock.Sqlmock) {
		return func(m sqlmock.Sqlmock) {
			m.ExpectQuery("ORIGINAL_LOGIN").
				WillReturnRows(sqlmock.NewRows([]string{"login", "granted"}).AddRow(login, granted))
		}
	}
	for name, tc := range map[string]struct {
		server     ServerInfo
		permission string
		prepare    func(sqlmock.Sqlmock)
		want       string
	}{
		"the name of the login needs quotes": {
			permission: "VIEW SERVER STATE",
			prepare:    permission(`DOMAIN\nd[1]`, 0),
			want: `The login DOMAIN\nd[1] does not have the permission VIEW SERVER STATE. ` +
				`Run as an administrator: GRANT VIEW SERVER STATE TO [DOMAIN\nd[1]]];`,
		},
		"user of an Azure SQL Database": {
			server:     azure,
			permission: "VIEW DATABASE STATE",
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(`USER_NAME.+DB_NAME`).
					WillReturnRows(sqlmock.NewRows([]string{"login", "granted"}).AddRow("monitoring", 0))
			},
			want: "The login monitoring does not have the permission VIEW DATABASE STATE. " +
				"Run as an administrator: GRANT VIEW DATABASE STATE TO [monitoring];",
		},
		"something else is missing": {
			permission: "VIEW SERVER STATE",
			prepare:    permission("monitoring", 1),
			want: "SQL Server refused the query of the login monitoring: " +
				"The user does not have permission to perform this action.",
		},
		"the question fails": {
			permission: "VIEW SERVER STATE",
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("ORIGINAL_LOGIN").WillReturnError(errors.New("connection reset"))
			},
			want: "SQL Server refused the query: The user does not have permission to perform this action.",
		},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			tc.prepare(mock)

			response := (mssqlFunctionTimeout{}).refusedResponse(t.Context(), db, tc.server, tc.permission, errPermissionDenied)

			assert.Equal(t, 403, response.Status)
			assert.Equal(t, tc.want, response.Message)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestStatePermission(t *testing.T) {
	azure := ServerInfo{
		MajorVersion:     12,
		AzureSQLDatabase: true,
	}
	for name, tc := range map[string]struct {
		server ServerInfo
		want   string
	}{
		"SQL Server 2019": {
			server: ServerInfo{
				MajorVersion: 15,
			},
			want: "VIEW SERVER STATE",
		},
		"SQL Server 2022": {
			server: ServerInfo{
				MajorVersion: 16,
			},
			want: "VIEW SERVER PERFORMANCE STATE",
		},
		"Azure SQL Database": {
			server: azure,
			want:   "VIEW DATABASE PERFORMANCE STATE",
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.server.serverStatePermission())
			assert.Equal(t, tc.want, FunctionsConfig{}.errorInfoPermission(tc.server))
		})
	}
	ringBuffer := FunctionsConfig{
		ErrorInfo: ErrorInfoConfig{
			UseRingBuffer: true,
		},
	}
	assert.Equal(t, "VIEW DATABASE STATE", ringBuffer.errorInfoPermission(azure))
}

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
