// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
