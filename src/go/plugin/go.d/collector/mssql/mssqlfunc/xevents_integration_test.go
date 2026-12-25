// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssqlfunc

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Execute the production query with controlled file rows. Prefix overlap must not let
// another session displace the selected session's latest event. No server objects are created.
func TestIntegration_XEventFileIsolation(t *testing.T) {
	db, err := sql.Open("sqlserver", getDSN(t))
	require.NoError(t, err)
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for pathName, path := range map[string]string{
		"Windows":    `C:\Logs\audit_1.xel`,
		"Linux":      "/var/opt/mssql/log/audit_1.xel",
		"Azure blob": "https://storage.example/container/audit_1.xel",
	} {
		t.Run(pathName, func(t *testing.T) {
			target := eventFileReadTarget(path)
			prefix := strings.TrimSuffix(path, ".xel")
			query := strings.Replace(
				queryErrorEvents,
				"sys.fn_xe_file_target_read_file(@filePath, NULL, NULL, NULL)",
				"@fileEvents",
				1,
			)
			rows, err := db.QueryContext(
				ctx, xeventIsolationFiles+query,
				sql.Named("files", target.likePattern()),
				sql.Named("from", ""),
				sql.Named("to", "~"),
				sql.Named("limit", 1),
				sql.Named("ownFile", prefix+"_0_134000000000000000.xel"),
				sql.Named("otherFile", prefix+"_0_other_0_134000000000000001.xel"),
				sql.Named("numericPrefixFile", prefix+"_0_0_134000000000000002.xel"),
				sql.Named("wildcardFile", strings.Replace(prefix, "audit_1", "auditX1", 1)+"_0_134000000000000003.xel"),
				sql.Named("expectedEvent", xeventIsolationEvent("expected", "2026-01-01T00:00:00.000Z")),
				sql.Named("foreignEvent", xeventIsolationEvent("foreign", "2026-01-02T00:00:00.000Z")),
			)
			require.NoError(t, err)
			defer rows.Close()
			require.True(t, rows.Next())
			var file, event string
			require.NoError(t, rows.Scan(&file, &event))
			assert.True(t, target.wrote(file))
			got, err := parseErrorEvent(event)
			require.NoError(t, err)
			assert.Equal(t, "expected", got.message)
			assert.False(t, rows.Next())
			require.NoError(t, rows.Err())

			// A wildcard can find another session before the oldest retained file of this one.
			oldest := strings.Replace(queryOldestEventFile,
				"sys.fn_xe_file_target_read_file(@filePath, NULL, NULL, NULL)", "@retained", 1)
			const retained = `
DECLARE @retained TABLE (file_name nvarchar(2048));
INSERT INTO @retained VALUES (@other), (@owned), (@current);
`
			want := prefix + "_0_134000000000000001.xel"
			var gotFile string
			err = db.QueryRowContext(ctx, retained+oldest,
				sql.Named("other", prefix+"_0_0_134000000000000000.xel"),
				sql.Named("owned", want),
				sql.Named("current", prefix+"_0_134000000000000002.xel"),
				sql.Named("files", target.likePattern())).Scan(&gotFile)
			require.NoError(t, err)
			assert.Equal(t, want, gotFile)
		})
	}
}

const xeventIsolationFiles = `
DECLARE @fileEvents TABLE (file_name nvarchar(2048), event_data nvarchar(max), object_name nvarchar(128));
INSERT INTO @fileEvents VALUES
  (@ownFile, @expectedEvent, 'error_reported'),
  (@otherFile, @foreignEvent, 'error_reported'),
  (@numericPrefixFile, @foreignEvent, 'error_reported'),
  (@wildcardFile, @foreignEvent, 'error_reported'),
  (@ownFile, @foreignEvent, 'unrelated_event');
`

func xeventIsolationEvent(value, timestamp string) string {
	return `<event name="error_reported" package="sqlserver" timestamp="` + timestamp + `"><data name="error_number"><value>50000</value></data>` +
		`<data name="severity"><value>16</value></data><data name="message"><value>` + value + `</value></data></event>`
}
