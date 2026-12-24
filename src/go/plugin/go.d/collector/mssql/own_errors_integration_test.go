// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssql

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The collector asks for its rights before it reads optional tables. Otherwise SQL Server records an error in every
// cycle, which hides the errors of applications in Error Info. The event session records the errors of the connections
// that have the application name of Netdata.
func TestIntegration_CollectionCausesNoErrors(t *testing.T) {
	admin := openAdmin(t)
	id := strings.ToLower(rand.Text())
	login, password, session := "nd_"+id, "Aa1_"+rand.Text(), "nd_it_errors_"+id
	mustExec(t, admin, fmt.Sprintf(`CREATE LOGIN [%[1]s] WITH PASSWORD = '%[2]s';
GRANT VIEW SERVER STATE TO [%[1]s];
GRANT VIEW ANY DEFINITION TO [%[1]s];`, login, password))
	mustExec(t, admin, fmt.Sprintf(`CREATE EVENT SESSION [%[1]s] ON SERVER
ADD EVENT sqlserver.error_reported(WHERE severity >= 11 AND sqlserver.client_app_name = N'%[2]s')
ADD TARGET package0.ring_buffer WITH (MAX_DISPATCH_LATENCY = 1 SECONDS);
ALTER EVENT SESSION [%[1]s] ON SERVER STATE = START;`, session, applicationName))
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		_, err := admin.ExecContext(ctx, fmt.Sprintf("DROP EVENT SESSION [%s] ON SERVER", session))
		assert.NoError(t, err)
		_, _ = admin.ExecContext(ctx, fmt.Sprintf("USE msdb; DROP USER IF EXISTS [%s]; USE master", login))
		_, err = admin.ExecContext(ctx, fmt.Sprintf("DROP LOGIN [%s]", login))
		assert.NoError(t, err)
	})

	dsn, err := url.Parse(getDSN(t))
	require.NoError(t, err)
	dsn.User = url.UserPassword(login, password)
	c := New()
	c.DSN = dsn.String()
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(context.WithoutCancel(t.Context()))
	require.NoError(t, c.Check(t.Context()))

	// Without msdb, then with a right that covers only the jobs.
	require.NoError(t, collectCycle(t, c, t.Context()))
	mustExec(t, admin, fmt.Sprintf(
		"USE msdb; CREATE USER [%[1]s] FOR LOGIN [%[1]s]; GRANT SELECT ON dbo.sysjobs TO [%[1]s]; USE master", login))
	require.NoError(t, collectCycle(t, c, t.Context()))

	_, err = c.db.ExecContext(t.Context(), "RAISERROR('last error of the test', 16, 1)")
	require.Error(t, err)
	var events string
	require.Eventually(t, func() bool {
		require.NoError(t, admin.QueryRowContext(t.Context(), `SELECT CAST(t.target_data AS nvarchar(max))
FROM sys.dm_xe_session_targets AS t
INNER JOIN sys.dm_xe_sessions AS s ON s.address = t.event_session_address
WHERE s.name = @p1`, session).Scan(&events))
		return strings.Contains(events, "last error of the test")
	}, 10*time.Second, 100*time.Millisecond)
	assert.Equal(t, 1, strings.Count(events, "<event name="), events)
}
