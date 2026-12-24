// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mssqlDriver "github.com/microsoft/go-mssqldb"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFetchMSSQLErrorRows_AzureSQLDatabaseUsesDatabaseRingBufferQuery(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("dm_xe_database_session_targets").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery("FROM sys.dm_xe_database_session_targets").
		WillReturnRows(sqlmock.NewRows([]string{
			"event_time", "error_number", "error_state", "message", "sql_text", "query_hash",
		}))

	router := newTestRouter(db)
	router.deps.(*testDeps).info = ServerInfo{
		MajorVersion:     12,
		AzureSQLDatabase: true,
	}
	router.cfg.ErrorInfo.UseRingBuffer = true

	status, _, rows, err := router.fetchMSSQLErrorRows(context.Background(), "netdata_errors", 500)
	require.NoError(t, err)
	assert.Equal(t, mssqlErrorAttrEnabled, status)
	assert.Empty(t, rows)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestMSSQLQueryHashToHex(t *testing.T) {
	tests := map[string]struct {
		raw  string
		want string
	}{
		"decimal uint64 becomes padded hex": {
			raw:  "5088882792278653941",
			want: "0x469F57F0015DFBF5",
		},
		"value above int64 range still converts": {
			raw:  "13087066542645627366",
			want: "0xB59E99AEAA4AC9E6",
		},
		"zero converts": {
			raw:  "0",
			want: "0x0000000000000000",
		},
		"already hex is passed through": {
			raw:  "0x469F57F0015DFBF5",
			want: "0x469F57F0015DFBF5",
		},
		"empty stays empty": {
			raw:  "",
			want: "",
		},
		"non numeric is dropped": {
			raw:  "not-a-hash",
			want: "",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, mssqlQueryHashToHex(tc.raw))
		})
	}
}

func TestQueryMSSQLErrorInfoEventFile_ReadsResolvedPathAndRawHash(t *testing.T) {
	query := strings.ToLower(queryMSSQLErrorInfoEventFile)

	// The path must come from the resolver, never be rebuilt from the session name.
	assert.Contains(t, query, "sys.fn_xe_file_target_read_file(@filepath, null, null, null)")
	assert.Contains(t, query, "replace(file_name, '\\', '/')")
	assert.Contains(t, query, "left(file_basename, len(@fileprefix)) = @fileprefix")
	assert.Contains(t, query, "right(file_basename, 4) = '.xel'")
	assert.Contains(t, query, "not like '%[^0123456789]%'")
	assert.NotContains(t, query, "@sessionname")
	// query_hash must stay raw: it exceeds bigint range, so SQL-side conversion overflows.
	assert.NotContains(t, query, "varbinary(8)")
	assert.Contains(t, query, `'nvarchar(32)') as query_hash`)
}

func TestQueryMSSQLErrorInfoEventFile_SQLServer2014Compatible(t *testing.T) {
	query := strings.ToLower(queryMSSQLErrorInfoEventFile)

	assert.NotContains(t, query, "timestamp_utc")
	assert.NotContains(t, query, "try_convert")
	assert.Contains(t, query, "cast(event_data as xml) as event_xml")
	assert.Contains(t, query, "event_xml.value('(/event/@timestamp)[1]', 'datetime2(7)') as event_time")
	assert.Contains(t, query, "order by event_time desc")
}

func TestFetchMSSQLErrorRows_BindsExactGeneratedFilePrefix(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("server_event_session_fields").
		WithArgs("netdata_errors").
		WillReturnRows(sqlmock.NewRows([]string{"file_path"}).AddRow(`C:\Logs\nd_err.xel`))
	mock.ExpectQuery("fn_xe_file_target_read_file").
		WithArgs(`C:\Logs\nd_err_0_*.xel`, `nd_err_0_`, "error_reported", 500).
		WillReturnRows(sqlmock.NewRows([]string{
			"event_time", "error_number", "error_state", "message", "sql_text", "query_hash",
		}))

	router := newTestRouter(db)

	status, _, rows, err := router.fetchMSSQLErrorRows(context.Background(), "netdata_errors", 500)
	require.NoError(t, err)
	assert.Equal(t, mssqlErrorAttrEnabled, status)
	assert.Empty(t, rows)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestFetchMSSQLErrorRows_FallsBackToSystemHealthEventFile(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("server_event_session_fields").WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("server_event_session_fields").WithArgs("system_health").
		WillReturnRows(sqlmock.NewRows([]string{"file_path"}).AddRow(`C:\MSSQL\Log\system_health.xel`))
	mock.ExpectQuery("fn_xe_file_target_read_file").
		WillReturnRows(sqlmock.NewRows([]string{
			"event_time", "error_number", "error_state", "message", "sql_text", "query_hash",
		}).AddRow(time.Now(), 208, 1, "system health error", "SELECT 1", nil))

	router := newTestRouter(db)

	status, source, rows, err := router.fetchMSSQLErrorRows(context.Background(), "netdata_errors", 500)
	require.NoError(t, err)
	assert.Equal(t, mssqlErrorAttrEnabled, status)
	assert.Equal(t, mssqlErrorSourceSystemHealth, source)
	require.Len(t, rows, 1)
	assert.Equal(t, mssqlErrorSourceSystemHealth, rows[0].Source)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestFetchMSSQLErrorRows_RetriesSystemHealthRingBufferAfterEventFileError(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("server_event_session_fields").WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("server_event_session_fields").WithArgs("system_health").
		WillReturnRows(sqlmock.NewRows([]string{"file_path"}).AddRow(`C:\MSSQL\Log\system_health.xel`))
	mock.ExpectQuery("fn_xe_file_target_read_file").WillReturnError(errors.New("event file unavailable"))
	mock.ExpectQuery("FROM sys.dm_xe_session_targets").WithArgs("system_health").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery("FROM sys.dm_xe_session_targets").
		WillReturnRows(sqlmock.NewRows([]string{
			"event_time", "error_number", "error_state", "message", "sql_text", "query_hash",
		}).AddRow(time.Now(), 208, 1, "system health error", "SELECT 1", nil))

	router := newTestRouter(db)

	status, _, rows, err := router.fetchMSSQLErrorRows(context.Background(), "netdata_errors", 500)
	require.NoError(t, err)
	assert.Equal(t, mssqlErrorAttrEnabled, status)
	require.Len(t, rows, 1)
	assert.Equal(t, mssqlErrorSourceSystemHealth, rows[0].Source)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestFetchMSSQLErrorRows_UsesSystemHealthRingBufferWhenFileLookupFails(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("server_event_session_fields").WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("server_event_session_fields").WithArgs("system_health").
		WillReturnError(errors.New("system health catalog unavailable"))
	mock.ExpectQuery("FROM sys.dm_xe_session_targets").WithArgs("system_health").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery("FROM sys.dm_xe_session_targets").
		WillReturnRows(sqlmock.NewRows([]string{
			"event_time", "error_number", "error_state", "message", "sql_text", "query_hash",
		}).AddRow(time.Now(), 208, 1, "system health error", "SELECT 1", nil))

	router := newTestRouter(db)

	status, _, rows, err := router.fetchMSSQLErrorRows(context.Background(), "netdata_errors", 500)
	require.NoError(t, err)
	assert.Equal(t, mssqlErrorAttrEnabled, status)
	require.Len(t, rows, 1)
	assert.Equal(t, mssqlErrorSourceSystemHealth, rows[0].Source)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestFetchMSSQLErrorRows_PreservesSystemHealthResolverErrors(t *testing.T) {
	tests := map[string]struct {
		err   error
		check func(*testing.T, error)
	}{
		"cancellation": {
			err:   context.Canceled,
			check: func(t *testing.T, err error) { assert.ErrorIs(t, err, context.Canceled) },
		},
		"timeout": {
			err:   context.DeadlineExceeded,
			check: func(t *testing.T, err error) { assert.ErrorIs(t, err, context.DeadlineExceeded) },
		},
		"permission": {
			err: mssqlDriver.Error{
				Number:  297,
				Message: "VIEW SERVER STATE permission was denied",
			},
			check: func(t *testing.T, err error) { assert.True(t, isPermissionError(err)) },
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
			require.NoError(t, err)
			defer db.Close()

			mock.ExpectQuery("server_event_session_fields").WillReturnError(sql.ErrNoRows)
			mock.ExpectQuery("server_event_session_fields").WithArgs("system_health").WillReturnError(tc.err)

			router := newTestRouter(db)

			status, source, rows, gotErr := router.fetchMSSQLErrorRows(context.Background(), "netdata_errors", 500)
			assert.Equal(t, mssqlErrorAttrNotSupported, status)
			assert.Equal(t, mssqlErrorSourceSystemHealth, source)
			assert.Nil(t, rows)
			tc.check(t, gotErr)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestFetchMSSQLErrorRows_FallsBackToSystemHealthRingBuffer(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("dm_xe_session_targets").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery("FROM sys.dm_xe_session_targets").WithArgs("system_health").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery("FROM sys.dm_xe_session_targets").
		WillReturnRows(sqlmock.NewRows([]string{
			"event_time", "error_number", "error_state", "message", "sql_text", "query_hash",
		}).AddRow(time.Now(), 208, 1, "system health error", "SELECT 1", nil))

	router := newTestRouter(db)
	router.cfg.ErrorInfo.UseRingBuffer = true

	status, _, rows, err := router.fetchMSSQLErrorRows(context.Background(), "netdata_errors", 500)
	require.NoError(t, err)
	assert.Equal(t, mssqlErrorAttrEnabled, status)
	require.Len(t, rows, 1)
	assert.Equal(t, mssqlErrorSourceSystemHealth, rows[0].Source)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestCollectErrorInfo_SystemHealthRingBufferAvailability(t *testing.T) {
	for name, tc := range map[string]struct {
		target     int
		wantStatus int
	}{
		"missing target":         {target: 0, wantStatus: 503},
		"empty available target": {target: 1, wantStatus: 200},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			mock.ExpectQuery("dm_xe_session_targets").WithArgs("netdata_errors").
				WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
			mock.ExpectQuery("dm_xe_session_targets").WithArgs("system_health").
				WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(tc.target))
			if tc.target > 0 {
				mock.ExpectQuery("WITH xevents").WithArgs("system_health", 500).
					WillReturnRows(sqlmock.NewRows([]string{"event_time", "error_number", "error_state", "message", "sql_text", "query_hash"}))
			}
			router := newTestRouter(db)
			router.deps.(*testDeps).info = ServerInfo{
				MajorVersion:     16,
				AzureSQLDatabase: false,
			}
			router.cfg.ErrorInfo.UseRingBuffer = true
			r := router.Handle(context.Background(), errorInfoMethodID, funcapi.ResolvedParams{})
			assert.Equal(t, tc.wantStatus, r.Status, r.Message)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestErrorInfoSystemHealthFallbackIsIdentified(t *testing.T) {
	assert.Contains(t, errorInfoHelp(mssqlErrorSourceSystemHealth), "does not capture every")
	found := false
	for _, col := range errorInfoColumns {
		if col.Name == "source" {
			found = true
			assert.True(t, col.Visible)
		}
	}
	assert.True(t, found, "source column must be exposed")
}

func TestCollectErrorInfo_ResolverTimeout(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("server_event_session_fields").WillReturnError(context.DeadlineExceeded)

	router := newTestRouter(db)
	handler := newFuncErrorInfo(router)

	response := handler.collectData(context.Background())
	assert.Equal(t, 504, response.Status)
	assert.Contains(t, response.Message, "timed out")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestCollectErrorInfo_ResolverCancellation(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("server_event_session_fields").WillReturnError(context.Canceled)

	router := newTestRouter(db)
	handler := newFuncErrorInfo(router)

	response := handler.collectData(context.Background())
	assert.Equal(t, 499, response.Status)
	assert.Contains(t, response.Message, "canceled")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestIsPermissionError_MissingServerState(t *testing.T) {
	err := mssqlDriver.Error{
		Number:  297,
		Message: "VIEW SERVER STATE permission was denied",
	}
	assert.True(t, isPermissionError(err))
}

func TestCollectErrorInfo_PermissionDenied(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("server_event_session_fields").
		WillReturnError(mssqlDriver.Error{
			Number:  297,
			Message: "VIEW SERVER PERFORMANCE STATE permission was denied",
		})

	router := newTestRouter(db)
	router.deps.(*testDeps).info = ServerInfo{
		MajorVersion:     16,
		AzureSQLDatabase: false,
	}
	handler := newFuncErrorInfo(router)

	resp := handler.collectData(context.Background())
	require.Equal(t, 403, resp.Status)
	assert.Contains(t, resp.Message, "VIEW SERVER PERFORMANCE STATE")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestFunctionPermissionMessagesMatchEngineAndVersion(t *testing.T) {
	tests := map[string]struct {
		majorVersion  int
		engineEdition int
		want          string
	}{
		"SQL Server 2022": {
			majorVersion:  16,
			engineEdition: 3,
			want:          "VIEW SERVER PERFORMANCE STATE",
		},
		"SQL Server 2019": {
			majorVersion:  15,
			engineEdition: 3,
			want:          "VIEW SERVER STATE",
		},
		"Azure SQL Database": {
			majorVersion:  12,
			engineEdition: engineEditionAzureSQLDatabase,
			want:          "VIEW DATABASE PERFORMANCE STATE",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			router := newTestRouter(nil)
			router.deps.(*testDeps).info = ServerInfo{
				MajorVersion:     tc.majorVersion,
				AzureSQLDatabase: tc.engineEdition == engineEditionAzureSQLDatabase,
			}
			assert.Contains(t, router.errorInfoPermissionMessage(), tc.want)
			assert.Contains(t, router.deps.ServerInfo().deadlockPermissionMessage(), tc.want)
			assert.Contains(t, router.topQueriesPermissionMessage(), tc.want)
		})
	}
}

func TestErrorInfoPermissionMessage_AzureSQLDatabaseRingBuffer(t *testing.T) {
	router := newTestRouter(nil)
	router.deps.(*testDeps).info = ServerInfo{
		MajorVersion:     12,
		AzureSQLDatabase: true,
	}
	router.cfg.ErrorInfo.UseRingBuffer = true

	assert.Contains(t, router.errorInfoPermissionMessage(), "VIEW DATABASE STATE")
}
