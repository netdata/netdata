// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mssqlDriver "github.com/microsoft/go-mssqldb"
	"github.com/stretchr/testify/assert"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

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

func TestIsPermissionError(t *testing.T) {
	denied := mssqlDriver.Error{
		Number:  823,
		Message: "The operating system returned error 5(Access is denied.) to SQL Server",
	}
	tests := map[string]struct {
		err  error
		want bool
	}{
		"number of a missing right": {err: mssqlDriver.Error{Number: 916}, want: true},
		"message about a right":     {err: mssqlDriver.Error{Number: 300, Message: "VIEW SERVER STATE permission was denied"}, want: true},
		"fatal error":               {err: fatalServerError{denied}, want: true},
		"another error":             {err: mssqlDriver.Error{Number: 1205, Message: "deadlocked"}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, isPermissionError(tc.err))
		})
	}
}

// fatalServerError has the message of a ServerError of the driver, which only the driver can create.
type fatalServerError struct {
	err mssqlDriver.Error
}

func (e fatalServerError) Error() string { return mssqlDriver.ServerError{}.Error() }
func (e fatalServerError) Unwrap() error { return e.err }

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
			db, mock := newMockDB(t)
			tc.prepare(mock)

			response := (functionTimeout{}).refusedResponse(t.Context(), db, tc.server, tc.permission, errPermissionDenied)

			assert.Equal(t, 403, response.Status)
			assert.Equal(t, tc.want, response.Message)
		})
	}
}

func TestPermissionProbe_Context(t *testing.T) {
	for name, want := range map[string]int{"deadline": 504, "cancellation": 499} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db, mock := newMockDB(t)
				mock.ExpectQuery("dm_os_tasks").WillReturnError(errPermissionDenied)
				mock.ExpectQuery("ORIGINAL_LOGIN").
					WillDelayFor(time.Second).
					WillReturnRows(sqlmock.NewRows([]string{"login", "granted"}).AddRow("monitoring", 1))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if want == 499 {
					time.AfterFunc(time.Millisecond, cancel)
				}
				response := callRunningQueries(ctx, &testDeps{db: db}, RunningQueriesConfig{Timeout: confopt.Duration(50 * time.Millisecond)}, "")
				assert.Equal(t, want, response.Status, response.Message)
			})
		})
	}
}

func expectMissingServerPermission(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("ORIGINAL_LOGIN").WithArgs("VIEW SERVER PERFORMANCE STATE").
		WillReturnRows(sqlmock.NewRows([]string{"login", "granted"}).AddRow("monitoring", false))
}
