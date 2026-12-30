// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssql

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The collector asks for its rights before it reads optional tables. Otherwise SQL Server records an error in every
// cycle, which hides the errors of applications in Error Info. The same is true for each request of a Function. The event
// session records the errors of the connections that have the application name of Netdata.
func TestIntegration_NetdataCausesNoErrors(t *testing.T) {
	admin := openAdmin(t)
	id := strings.ToLower(rand.Text())
	login, password, session := "nd_"+id, "Aa1_"+rand.Text(), "nd_it_errors_"+id
	mustExec(t, admin, fmt.Sprintf(`CREATE LOGIN [%[1]s] WITH PASSWORD = '%[2]s';
GRANT VIEW SERVER STATE TO [%[1]s];
GRANT VIEW ANY DEFINITION TO [%[1]s];`, login, password))
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		_, _ = admin.ExecContext(ctx, fmt.Sprintf("USE msdb; DROP USER IF EXISTS [%s]; USE master", login))
		_, err := admin.ExecContext(ctx, fmt.Sprintf("DROP LOGIN [%s]", login))
		assert.NoError(t, err)
	})
	mustExec(t, admin, fmt.Sprintf(`CREATE EVENT SESSION [%[1]s] ON SERVER
ADD EVENT sqlserver.error_reported(WHERE severity >= 11 AND sqlserver.client_app_name = N'%[2]s')
ADD TARGET package0.ring_buffer WITH (MAX_DISPATCH_LATENCY = 1 SECONDS)`, session, applicationName))
	t.Cleanup(func() {
		_, err := admin.ExecContext(
			context.WithoutCancel(t.Context()),
			fmt.Sprintf("DROP EVENT SESSION [%s] ON SERVER", session),
		)
		assert.NoError(t, err)
	})
	mustExec(t, admin, fmt.Sprintf("ALTER EVENT SESSION [%s] ON SERVER STATE = START", session))
	closed, reserved := "nd_closed_"+id, "nd_reserved_"+id
	for _, database := range []string{closed, reserved} {
		mustExec(t, admin, fmt.Sprintf("CREATE DATABASE [%s]", database))
		t.Cleanup(func() {
			_, err := admin.ExecContext(context.WithoutCancel(t.Context()), fmt.Sprintf(
				"ALTER DATABASE [%[1]s] SET SINGLE_USER WITH ROLLBACK IMMEDIATE; DROP DATABASE [%[1]s]", database))
			assert.NoError(t, err)
		})
		mustExec(t, admin, fmt.Sprintf(
			"ALTER DATABASE [%s] SET QUERY_STORE = ON (QUERY_CAPTURE_MODE = ALL)", database))
	}
	mustExec(t, admin, fmt.Sprintf(
		"CREATE TABLE [%s].dbo.orders (id int); ALTER DATABASE [%s] SET RESTRICTED_USER", closed, reserved))
	// Query Store does not record the queries of the first moment after it was turned on.
	require.Eventually(t, func() bool {
		mustExec(t, admin, fmt.Sprintf("EXEC [%s].sys.sp_executesql N'SELECT COUNT(*) FROM dbo.orders'", closed))
		var recorded int
		require.NoError(t, admin.QueryRowContext(t.Context(), fmt.Sprintf(
			"SELECT COUNT(*) FROM [%s].sys.query_store_runtime_stats", closed)).Scan(&recorded))
		return recorded > 0
	}, 10*time.Second, 100*time.Millisecond)

	dsn, err := url.Parse(getDSN(t))
	require.NoError(t, err)
	dsn.User = url.UserPassword(login, password)
	c := New()
	c.DSN = dsn.String()
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(context.WithoutCancel(t.Context()))
	require.NoError(t, c.Check(t.Context()))

	// A session with the application name of a job step makes the Functions and the session history look for the job.
	job := "nd_job_" + id
	var jobStep string
	require.NoError(t, admin.QueryRowContext(t.Context(), `DECLARE @id uniqueidentifier;
EXEC msdb.dbo.sp_add_job @job_name = @p1, @job_id = @id OUTPUT;
SELECT 'SQLAgent - TSQL JobStep (Job ' + CONVERT(varchar(34), CONVERT(binary(16), @id), 1) + ' : Step 1)'`, job).Scan(&jobStep))
	t.Cleanup(func() {
		_, err := admin.ExecContext(
			context.WithoutCancel(t.Context()),
			"EXEC msdb.dbo.sp_delete_job @job_name = @p1",
			job,
		)
		assert.NoError(t, err)
	})
	runJobStep(t, jobStep)
	require.Eventually(t, func() bool {
		var running int
		require.NoError(t, admin.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sys.dm_exec_requests AS r
INNER JOIN sys.dm_exec_sessions AS s ON s.session_id = r.session_id WHERE s.program_name = @p1`, jobStep).Scan(&running))
		return running == 1
	}, 10*time.Second, 50*time.Millisecond)
	readApplications := func() string {
		response := callFunction(t.Context(), c.funcRouter, "running-queries")
		require.Equal(t, 200, response.Status, response.Message)
		_, sessions, err := mssqlfunc.NewSessionSampler(c.db).Read(t.Context())
		require.NoError(t, err)
		applications := fmt.Sprintln(response.Data)
		for _, s := range sessions {
			applications += "sample: " + s.Application + "\n"
		}
		return applications
	}
	applications := readApplications()
	assert.Contains(t, applications, "sample: "+jobStep)
	assert.Equal(t, 2, strings.Count(applications, jobStep), applications)

	// No grant, then a grant missing one required column. Neither should trigger a refused read.
	require.NoError(t, collectCycle(t, c, t.Context()))
	mustExec(t, admin, fmt.Sprintf(`USE msdb;
CREATE USER [%[1]s] FOR LOGIN [%[1]s];
GRANT SELECT ON dbo.sysjobs (job_id, name) TO [%[1]s];
GRANT SELECT ON dbo.sysjobhistory (job_id, instance_id, run_date, run_time, run_duration, step_id) TO [%[1]s];
GRANT SELECT ON dbo.sysjobactivity (job_id, session_id, start_execution_date) TO [%[1]s];
USE master`, login))
	require.NoError(t, collectCycle(t, c, t.Context()))
	readJobAccess := func() (jobAccess, error) {
		require.NoError(t, c.connect(t.Context()))
		defer c.disconnect()
		return c.queryJobAccess(t.Context())
	}
	_, err = readJobAccess()
	assert.Error(t, err)

	// Grant just the columns the queries use. History and activity are independent.
	for _, step := range []struct {
		grant string
		want  jobAccess
	}{
		{"dbo.sysjobs (enabled)", jobAccess{}},
		{"dbo.sysjobhistory (run_status)", jobAccess{history: true}},
		{"dbo.sysjobactivity (stop_execution_date)", jobAccess{history: true, activity: true}},
	} {
		mustExec(t, admin, fmt.Sprintf("USE msdb; GRANT SELECT ON %s TO [%s]; USE master", step.grant, login))
		got, err := readJobAccess()
		require.NoError(t, err)
		assert.Equal(t, step.want, got)
		require.NoError(t, collectCycle(t, c, t.Context()))
	}
	mustExec(t, admin, fmt.Sprintf("USE msdb; GRANT SELECT ON dbo.sysjobs TO [%s]; USE master", login))
	require.NoError(t, collectCycle(t, c, t.Context()))
	assert.Equal(t, 2, strings.Count(readApplications(), `SQLAgent - Job "`+job+`", step 1`))

	// Every login can read the backup history by default. An administrator can take away the right or close msdb.
	for _, step := range []struct {
		change   string
		readable bool
	}{
		{"DENY SELECT ON dbo.backupset (time_zone)", false},
		{"GRANT SELECT ON dbo.backupset (time_zone)", true},
		{"DENY SELECT ON dbo.restorehistory", false},
		{"GRANT SELECT ON dbo.restorehistory", true},
		{"DENY CONNECT", false},
		{"GRANT CONNECT", true},
	} {
		mustExec(t, admin, fmt.Sprintf("USE msdb; %s TO [%s]; USE master", step.change, login))
		ages := timesWithoutBackup(t, c)
		if step.readable {
			assert.Contains(t, ages, closed+" full", step.change)
		} else {
			assert.Empty(t, ages, step.change)
		}
		require.NoError(t, collectCycle(t, c, t.Context()))
		readApplications()
	}

	callFunctions := func(statuses ...int) {
		for _, method := range []string{
			"top-queries", "query-history", "query-plan", "plan-history", "running-queries", "deadlock-info", "error-info",
		} {
			response := callFunction(t.Context(), c.funcRouter, method)
			assert.Contains(t, statuses, response.Status, "%s: %s", method, response.Message)
		}
	}
	// The Functions that need Query Store refuse a login that cannot open any database.
	callFunctions(200, 403)
	mustExec(t, admin, fmt.Sprintf("GRANT CONNECT ANY DATABASE TO [%s]", login))
	callFunctions(200)

	// Test the distributor's access checks without requiring replication on the test server.
	distribution := createTestDatabase(t, admin, "distribution")
	mustExec(t, admin, fmt.Sprintf(`USE [%[1]s];
CREATE USER [%[2]s] FOR LOGIN [%[2]s];
CREATE TABLE dbo.MSreplication_monitordata (publisher_db int, publication int, status int, warning int,
  worst_latency int, best_latency int, avg_latency int, isagentrunningnow int);
CREATE TABLE dbo.MSpublications (publication_id int, publisher_db int, publication int);
CREATE TABLE dbo.MSsubscriptions (publication_id int, subscription_type int);
GRANT SELECT ON dbo.MSreplication_monitordata (publication) TO [%[2]s];
GRANT SELECT ON dbo.MSpublications (publication_id) TO [%[2]s];
GRANT SELECT ON dbo.MSsubscriptions (publication_id) TO [%[2]s];
USE master`, distribution, login))
	query := strings.ReplaceAll(queryReplicationAccess, "distribution.dbo.", distribution+".dbo.")
	for _, step := range []struct {
		grant                       string
		publications, subscriptions bool
	}{
		{"", false, false},
		{"MSreplication_monitordata", true, false},
		{"MSsubscriptions (subscription_type)", true, false},
		{"MSpublications (publisher_db, publication)", true, true},
	} {
		if step.grant != "" {
			mustExec(
				t,
				admin,
				fmt.Sprintf("USE [%s]; GRANT SELECT ON dbo.%s TO [%s]; USE master", distribution, step.grant, login),
			)
		}
		var publications, subscriptions bool
		require.NoError(t, c.db.QueryRowContext(t.Context(), query).Scan(&publications, &subscriptions))
		assert.Equal(t, step.publications, publications, step.grant)
		assert.Equal(t, step.subscriptions, subscriptions, step.grant)
	}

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

// runJobStep keeps a request running under the application name of a job step until the test ends.
func runJobStep(t *testing.T, application string) {
	dsn, err := url.Parse(getDSN(t))
	require.NoError(t, err)
	query := dsn.Query()
	query.Set("app name", application)
	dsn.RawQuery = query.Encode()
	db, err := sql.Open("sqlserver", dsn.String())
	require.NoError(t, err)
	require.NoError(t, db.PingContext(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = db.ExecContext(ctx, "WAITFOR DELAY '00:10:00'")
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		_ = db.Close()
	})
}
