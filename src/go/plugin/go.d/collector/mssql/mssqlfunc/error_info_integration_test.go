// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssqlfunc

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// Reads errors as a login with only the documented rights, with an event session of the first version of the
// integration page, after the upgrade of that session, and without it. Leaves a small event file in the log folder of
// the server. Run with MSSQL_DSN of a sysadmin login and go test -tags=integration -run TestIntegration_ErrorInfo.
func TestIntegration_ErrorInfo(t *testing.T) {
	lab := newSessionLab(t)
	login := lab.newLogin(t)
	lab.exec(t, fmt.Sprintf("USE master; GRANT %s TO [%s]", lab.info.serverStatePermission(), login.name))

	eventSession := "nd_it_" + strings.TrimPrefix(lab.database, "nd_sessions_")
	lab.exec(t, fmt.Sprintf(`USE master; CREATE EVENT SESSION [%[1]s] ON SERVER
ADD EVENT sqlserver.error_reported(ACTION(sqlserver.sql_text, sqlserver.query_hash))
ADD TARGET package0.event_file (SET filename = N'%[1]s'),
ADD TARGET package0.ring_buffer
WITH (STARTUP_STATE = ON);
ALTER EVENT SESSION [%[1]s] ON SERVER STATE = START;`, eventSession))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := lab.admin.ExecContext(ctx, fmt.Sprintf("USE master; DROP EVENT SESSION [%s] ON SERVER", eventSession))
		assert.NoError(t, err)
	})

	call := func(t *testing.T, cfg ErrorInfoConfig, args ...string) *funcapi.FunctionResponse {
		t.Helper()
		response := newRouter(&testDeps{
			db:   login.db,
			info: lab.info,
		}, logger.New(), FunctionsConfig{
			ErrorInfo: cfg,
		}).HandleRaw(t.Context(), funcapi.RawMethodRequest{
			Method: errorInfoMethodID,
			Args:   args,
		})
		require.Equal(t, 200, response.Status, response.Message)
		return response
	}
	messages := func(t *testing.T, response *funcapi.FunctionResponse) string {
		t.Helper()
		var b strings.Builder
		for _, row := range tableRows(t, response, "Message") {
			fmt.Fprintln(&b, row[0])
		}
		return b.String()
	}

	client, err := sql.Open("sqlserver", lab.sessionDSN("nd-errors", lab.database))
	require.NoError(t, err)
	defer client.Close()
	client.SetMaxOpenConns(1)
	// Other tests can add errors, so each of these has the name of the database.
	mark := func(n int) string { return fmt.Sprintf("%s %d", lab.database, n) }
	fail := func(t *testing.T, n int) {
		t.Helper()
		_, err := client.ExecContext(t.Context(), fmt.Sprintf(
			"PRINT @text; RAISERROR('%[1]s info', 10, 1); RAISERROR('%[1]s', 16, 3)", mark(n)),
			sql.Named("text", mark(n)+" print"))
		require.ErrorContains(t, err, mark(n))
	}
	failedLogin := func(t *testing.T, name string) {
		t.Helper()
		dsn, err := url.Parse(lab.sessionDSN("nd-login", "master"))
		require.NoError(t, err)
		dsn.User = url.UserPassword(name, "wrong")
		db, err := sql.Open("sqlserver", dsn.String())
		require.NoError(t, err)
		defer db.Close()
		require.Error(t, db.PingContext(t.Context()))
	}

	require.Eventually(t, func() bool { return lab.now(t).Nanosecond() < int(200*time.Millisecond) }, 2*time.Second, 20*time.Millisecond)
	fail(t, 1)

	// SQL Server keeps events in memory for up to 30 seconds. The first read must find the error.
	t.Run("the event session has only the query", func(t *testing.T) {
		response := call(t, ErrorInfoConfig{
			SessionName: eventSession,
		})
		text := messages(t, response)
		assert.Contains(t, text, "This event session does not record application, login, host and database.")
		assert.Contains(t, text, mark(1))
		assert.NotContains(t, text, mark(1)+" print")
		assert.NotContains(t, text, mark(1)+" info")
	})

	// The commands of the integration page.
	lab.exec(t, fmt.Sprintf(`USE master; ALTER EVENT SESSION [%[1]s] ON SERVER DROP EVENT sqlserver.error_reported;
ALTER EVENT SESSION [%[1]s] ON SERVER ADD EVENT sqlserver.error_reported(
  ACTION(sqlserver.sql_text, sqlserver.query_hash, sqlserver.client_app_name, sqlserver.client_hostname,
         sqlserver.server_principal_name, sqlserver.database_name)
  WHERE severity >= 11 OR error_number = 825 OR error_number = 833
);`, eventSession))
	fail(t, 2)
	failedLogin(t, login.name)
	failedLogin(t, "nd_nobody_"+lab.database)

	for name, cfg := range map[string]ErrorInfoConfig{
		"files after the upgrade":       {SessionName: eventSession},
		"ring buffer after the upgrade": {SessionName: eventSession, UseRingBuffer: true},
	} {
		t.Run(name, func(t *testing.T) {
			response := call(t, cfg)
			text := messages(t, response)
			assert.NotContains(t, text, "does not record")
			assert.NotContains(t, text, "system_health")
			assert.NotContains(t, text, "Not recorded")
			assert.NotContains(t, text, "May be incomplete")
			assert.Contains(t, text, mark(1))
			assert.Equal(t, 1, strings.Count(text, "Login failed for user '"+login.name+"'"), text)
			assert.Equal(t, 1, strings.Count(text, "Login failed for user 'nd_nobody_"+lab.database+"'"), text)

			columns := []string{"Error", "Severity", "Message", "Application", "Login", "Database", "State"}
			var rows [][]any
			for _, row := range tableRows(t, response, append(columns, "Host", "Query")...) {
				if row[2] == mark(2) {
					rows = append(rows, row)
				}
			}
			require.Len(t, rows, 1)
			row := rows[0]
			assert.Equal(t, []any{50000, 16, mark(2), "nd-errors", lab.login, lab.database, 3}, row[:len(columns)])
			assert.NotNil(t, row[len(columns)])
			assert.Contains(t, row[len(columns)+1], "PRINT @text; RAISERROR")
			assert.NotContains(t, row[len(columns)+1], "nvarchar", "the parameter list")
		})
	}
	t.Run("a timeframe without errors", func(t *testing.T) {
		response := call(t, ErrorInfoConfig{
			SessionName: eventSession,
		}, "after:-86400", "before:-82800")
		assert.NotContains(t, messages(t, response), mark(1))
	})
	t.Run("system_health selected directly", func(t *testing.T) {
		for _, ring := range []bool{false, true} {
			response := call(t, ErrorInfoConfig{
				SessionName:   strings.ToUpper(healthSessionName), // SQL Server ignores the case of the name.
				UseRingBuffer: ring,
			})
			text := messages(t, response)
			assert.Contains(t, text, "system_health, which records only")
			assert.NotContains(t, text, mark(2))
		}
	})
	t.Run("without the event session", func(t *testing.T) {
		for _, ring := range []bool{false, true} {
			response := call(t, ErrorInfoConfig{
				SessionName:   "nd_missing",
				UseRingBuffer: ring,
			})
			text := messages(t, response)
			assert.True(t, strings.HasPrefix(text, "The event session nd_missing was not found. This result comes from system_health"), text)
			assert.NotContains(t, text, mark(2))
		}
	})
}
