// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMSSQLFunctions_SharedServerInfo(t *testing.T) {
	for name, tc := range map[string]struct {
		version    string
		edition    int
		firstRead  string // the first read of query-history on this edition
		permission string
	}{
		"SQL Server 2017":                {"14.0.3540.1", 3, "sys.all_objects", "VIEW SERVER STATE"},
		"SQL Server 2022":                {"16.0.4265.3", 3, "sys.all_objects", "VIEW SERVER PERFORMANCE STATE"},
		"Azure Database":                 {"12.0.2000.8", 5, "sys.database_query_store_options", "VIEW DATABASE PERFORMANCE STATE"},
		"Azure MI with major version 12": {"12.0.2000.8", 8, "sys.all_objects", "VIEW SERVER STATE"},
		"Azure MI":                       {"16.0.4265.3", 8, "sys.all_objects", "VIEW SERVER PERFORMANCE STATE"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, loadedByMetrics := range []bool{false, true} {
				db, mock, err := sqlmock.New()
				require.NoError(t, err)
				defer db.Close()

				c := New()
				c.functionDB = db
				handler := mssqlfunc.NewRouter(functionDeps{
					collector: c,
				}, c.Logger, c.Functions)
				if loadedByMetrics {
					// The router must observe properties populated after its construction.
					c.serverInfo.Store(&serverInfo{
						version:       tc.version,
						majorVersion:  parseMajorVersion(tc.version),
						engineEdition: tc.edition,
					})
				} else {
					mock.ExpectQuery("ProductVersion.*EngineEdition").
						WillReturnRows(sqlmock.NewRows([]string{"version", "engine_edition"}).AddRow(tc.version, tc.edition))
				}

				for range 2 {
					mock.ExpectQuery(tc.firstRead).WillReturnError(errors.New("permission was denied"))
					mock.ExpectQuery("HAS_PERMS_BY_NAME").WithArgs(tc.permission).
						WillReturnRows(sqlmock.NewRows([]string{"login", "granted"}).AddRow("monitoring", 0))
					response := callFunction(t.Context(), handler, "query-history")
					assert.Equal(t, 403, response.Status, response.Message)
					assert.Contains(t, response.Message, tc.permission)
				}
				assert.Equal(t, tc.version, c.currentServerInfo().version)
				assert.Equal(t, tc.edition, c.currentServerInfo().engineEdition)
				info := functionDeps{collector: c}.ServerInfo()
				assert.Equal(t, tc.edition == 8, info.AzureSQLManagedInstance)
				assert.Nil(t, c.db, "Functions must not open a metrics pool")
				require.NoError(t, mock.ExpectationsWereMet())
			}
		})
	}
}
