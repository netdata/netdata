// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssqlfunc

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	_ "github.com/microsoft/go-mssqldb"
	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func getDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("MSSQL_DSN")
	if dsn == "" {
		t.Skip("MSSQL_DSN environment variable not set")
	}
	// Tests put a login with few rights into the URL. With an ODBC string they would keep its login and prove nothing.
	require.True(t, strings.HasPrefix(dsn, "sqlserver://"), "MSSQL_DSN is not a sqlserver:// URL")
	return dsn
}

// openAdmin connects to the server of the tests with the login of MSSQL_DSN.
func openAdmin(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlserver", getDSN(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// serverLab creates databases, logins and event sessions, and drops them at the end of the test.
type serverLab struct {
	admin *sql.DB
	login string // of admin
	info  ServerInfo
}

func newServerLab(t *testing.T) *serverLab {
	t.Helper()
	lab := &serverLab{
		admin: openAdmin(t),
	}
	var version string
	var edition int
	require.NoError(t, lab.admin.QueryRowContext(t.Context(), `
SELECT SUSER_SNAME(), CAST(SERVERPROPERTY('ProductVersion') AS varchar(32)), CAST(SERVERPROPERTY('EngineEdition') AS int)`,
	).Scan(&lab.login, &version, &edition))
	lab.info = NewServerInfo(version, edition)
	return lab
}

func (l *serverLab) exec(t *testing.T, statement string) {
	t.Helper()
	_, err := l.admin.ExecContext(t.Context(), statement)
	require.NoError(t, err)
}

// execIn runs a batch in a database.
func (l *serverLab) execIn(t *testing.T, database, batch string) {
	t.Helper()
	_, err := l.admin.ExecContext(
		t.Context(),
		"EXEC "+databasePrefix(database)+"sys.sp_executesql @batch",
		sql.Named("batch", batch),
	)
	require.NoError(t, err)
}

// createDatabase returns the name of the database, which has the purpose in it.
func (l *serverLab) createDatabase(t *testing.T, purpose string) string {
	t.Helper()
	name := fmt.Sprintf("nd_%s_%d", purpose, time.Now().UnixNano())
	l.exec(t, "USE master; CREATE DATABASE "+quotedDatabase(name))
	t.Cleanup(func() {
		_, err := l.admin.ExecContext(context.Background(), fmt.Sprintf(
			"USE master; ALTER DATABASE %[1]s SET SINGLE_USER WITH ROLLBACK IMMEDIATE; DROP DATABASE %[1]s",
			quotedDatabase(name),
		))
		assert.NoError(t, err)
	})
	return name
}

func quotedDatabase(name string) string { return strings.TrimSuffix(databasePrefix(name), ".") }

// recordQueries turns Query Store on for all queries of a database.
func (l *serverLab) recordQueries(t *testing.T, database string) {
	t.Helper()
	l.exec(t, "USE master; ALTER DATABASE "+quotedDatabase(database)+" SET QUERY_STORE = ON (QUERY_CAPTURE_MODE = ALL)")
}

// Query Store may report ON before it captures the first execution. Wait
// for a separate marker so measured statements run exactly the requested times.
func (l *serverLab) waitForQueryCapture(t *testing.T, database string) {
	t.Helper()
	const marker = "SELECT COUNT(*) AS netdata_capture_probe FROM sys.objects"
	waitFor(t, func() bool {
		l.execIn(t, database, marker)
		var count int
		err := l.admin.QueryRowContext(t.Context(), fmt.Sprintf(`
SELECT COUNT(*)
FROM %[1]ssys.query_store_query_text t
JOIN %[1]ssys.query_store_query q ON q.query_text_id = t.query_text_id
JOIN %[1]ssys.query_store_plan p ON p.query_id = q.query_id
JOIN %[1]ssys.query_store_runtime_stats s ON s.plan_id = p.plan_id
WHERE t.query_sql_text = @marker`, databasePrefix(database)), sql.Named("marker", marker)).Scan(&count)
		require.NoError(t, err)
		return count > 0
	}, "Query Store did not capture the probe in %s", database)
}

// newEventSession creates an event session, which does not run yet. The definition has %[1]s where the name of its file
// belongs.
func (l *serverLab) newEventSession(t *testing.T, definition string) string {
	t.Helper()
	name := fmt.Sprintf("nd_it_%d", time.Now().UnixNano())
	l.exec(t, fmt.Sprintf("USE master; CREATE EVENT SESSION [%[1]s] ON SERVER\n"+definition, name))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := l.admin.ExecContext(ctx, fmt.Sprintf("USE master; DROP EVENT SESSION [%s] ON SERVER", name))
		assert.NoError(t, err)
	})
	return name
}

func (l *serverLab) now(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	require.NoError(t, l.admin.QueryRowContext(t.Context(), "SELECT SYSDATETIMEOFFSET()").Scan(&now))
	return now
}

type labLogin struct {
	name string
	db   *sql.DB
}

// newLogin creates a login without any rights. Its connections use master.
func (l *serverLab) newLogin(t *testing.T) labLogin {
	t.Helper()
	password := "Aa1_" + rand.Text()
	name := "nd_" + strings.ToLower(rand.Text())
	l.exec(t, fmt.Sprintf("USE master; CREATE LOGIN [%s] WITH PASSWORD = '%s'", name, password))
	dsn := labDSN(t, "nd-restricted", "master")
	dsn.User = url.UserPassword(name, password)
	db, err := sql.Open("sqlserver", dsn.String())
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		_ = db.Close()
		// SQL Server refuses this until it has ended the session of the login.
		waitFor(t, func() bool {
			_, err := l.admin.ExecContext(context.Background(), fmt.Sprintf("DROP LOGIN [%s]", name))
			return err == nil
		}, "the login %s could not be dropped", name)
	})
	return labLogin{
		name: name,
		db:   db,
	}
}

// labDSN is MSSQL_DSN with another application and database.
func labDSN(t *testing.T, app, database string) *url.URL {
	t.Helper()
	dsn, err := url.Parse(getDSN(t))
	require.NoError(t, err)
	query := dsn.Query()
	query.Set("app name", app)
	query.Set("database", database)
	dsn.RawQuery = query.Encode()
	return dsn
}

// sessionLab is a database with sessions that a test controls.
type sessionLab struct {
	*serverLab
	database string
}

func newSessionLab(t *testing.T) *sessionLab {
	t.Helper()
	server := newServerLab(t)
	lab := &sessionLab{
		serverLab: server,
		database:  server.createDatabase(t, "sessions"),
	}
	lab.run(t, `
CREATE TABLE dbo.t (id int PRIMARY KEY, v int);
INSERT dbo.t SELECT TOP 1000 ROW_NUMBER() OVER (ORDER BY (SELECT 1)), 0 FROM sys.all_objects;
CREATE TABLE dbo.big (id int IDENTITY PRIMARY KEY, v int, pad char(200) DEFAULT 'x');
INSERT dbo.big (v) SELECT TOP 300000 1 FROM sys.all_objects AS a CROSS JOIN sys.all_objects AS b;`)
	return lab
}

// run runs a batch in the database of the lab.
func (l *sessionLab) run(t *testing.T, batch string) {
	t.Helper()
	l.execIn(t, l.database, batch)
}

// eventually waits until a query about a session counts something.
func (l *sessionLab) eventually(t *testing.T, query string, session *labSession) {
	t.Helper()
	require.Eventually(t, func() bool {
		var n int
		err := l.admin.QueryRowContext(t.Context(), query, sql.Named("id", session.id)).Scan(&n)
		return err == nil && n > 0
	}, 15*time.Second, 50*time.Millisecond, "%s never got to the state the test needs", session.app)
}

func (l *sessionLab) waitBlocked(t *testing.T, session *labSession) {
	t.Helper()
	l.eventually(t, `SELECT COUNT(*) FROM sys.dm_os_waiting_tasks
WHERE session_id = @id AND blocking_session_id <> session_id AND wait_type LIKE 'LCK%'`, session)
}

func (l *sessionLab) waitForDelay(t *testing.T, session *labSession) {
	t.Helper()
	l.eventually(t, `SELECT COUNT(*) FROM sys.dm_exec_requests
WHERE session_id = @id AND wait_type = 'WAITFOR'`, session)
}

type labSession struct {
	t    *testing.T
	ctx  context.Context
	app  string
	db   *sql.DB
	conn *sql.Conn
	id   int
}

// newLabSession prepares a session that ends, with its transaction, when the test does.
func newLabSession(t *testing.T, app, database string) *labSession {
	t.Helper()
	db, err := sql.Open("sqlserver", labDSN(t, app, database).String())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(func() {
		cancel()
		_ = db.Close()
	})
	return &labSession{
		t:   t,
		ctx: ctx,
		app: app,
		db:  db,
	}
}

func openLabSession(t *testing.T, app, database string) *labSession {
	t.Helper()
	session := newLabSession(t, app, database)
	require.NoError(t, session.connect())
	return session
}

func (l *sessionLab) open(t *testing.T, app string) *labSession {
	t.Helper()
	return openLabSession(t, app, l.database)
}

func (s *labSession) connect() error {
	conn, err := s.db.Conn(s.ctx)
	if err != nil {
		return err
	}
	s.conn = conn
	s.t.Cleanup(func() { _ = conn.Close() })
	return conn.QueryRowContext(s.ctx, "SELECT @@SPID").Scan(&s.id)
}

func (s *labSession) spid() string { return fmt.Sprint(s.id) }

func (s *labSession) exec(statement string, args ...any) {
	s.t.Helper()
	_, err := s.conn.ExecContext(s.ctx, statement, args...)
	require.NoError(s.t, err)
}

// start runs a statement that does not end before the test does.
func (s *labSession) start(statement string) {
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(s.ctx)
	go func() {
		defer close(done)
		_, _ = s.conn.ExecContext(ctx, statement)
	}()
	s.t.Cleanup(func() {
		cancel()
		<-done
	})
}

// planLab has a database with recorded plans, and one that a restricted login cannot open.
type planLab struct {
	*serverLab
	shop, hidden string
}

func newPlanLab(t *testing.T) *planLab {
	t.Helper()
	server := newServerLab(t)
	lab := &planLab{
		serverLab: server,
		shop:      server.createDatabase(t, "plans ]'"),
		hidden:    server.createDatabase(t, "hidden"),
	}
	lab.recordQueries(t, lab.shop)
	lab.recordQueries(t, lab.hidden)
	// Customer 1 has nearly all orders. Customers 2 to 1001 have one each.
	lab.run(t, `
CREATE TABLE dbo.orders (id INT IDENTITY PRIMARY KEY, customer INT NOT NULL, status INT NOT NULL, pad CHAR(100) NOT NULL DEFAULT 'x');
INSERT dbo.orders (customer, status)
SELECT TOP 201000 CASE WHEN n <= 1000 THEN n + 1 ELSE 1 END, n % 3
FROM (SELECT ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) AS n FROM sys.all_columns AS a CROSS JOIN sys.all_columns AS b) AS numbers;
CREATE INDEX ix_customer ON dbo.orders (customer);
CREATE TABLE dbo.customers (id INT PRIMARY KEY, email VARCHAR(100) NOT NULL);
INSERT dbo.customers SELECT id, CONCAT('user', id, '@example.com') FROM dbo.orders WHERE id <= 2000;`)
	lab.run(t, `CREATE PROCEDURE dbo.customer_orders @customer INT AS
SELECT COUNT(pad) AS changed_plan FROM dbo.orders WHERE customer = @customer AND status = 1`)
	return lab
}

// run runs a batch in the shop database.
func (l *planLab) run(t *testing.T, batch string) {
	t.Helper()
	l.execIn(t, l.shop, batch)
}

func (l *planLab) call(
	t *testing.T,
	db Queryer,
	cfg FunctionsConfig,
	method string,
	selections map[string]string,
) *funcapi.FunctionResponse {
	t.Helper()
	values := make(map[string][]string)
	for name, value := range selections {
		values[name] = []string{value}
	}
	payload, err := json.Marshal(map[string]any{
		"selections": values,
	})
	require.NoError(t, err)
	router := newRouter(&testDeps{
		db:   db,
		info: l.info,
	}, logger.New(), cfg)
	if method == runningQueriesMethodID {
		return router.Handle(t.Context(), method, funcapi.ResolvedParams{})
	}
	return router.HandleRaw(t.Context(), funcapi.RawMethodRequest{
		Method:  method,
		Payload: payload,
	})
}

// find returns the row of the query whose text has the marker. It waits, because SQL Server records runs with a delay.
func (l *planLab) find(t *testing.T, db Queryer, method, marker string) map[string]any {
	t.Helper()
	var found map[string]any
	waitFor(t, func() bool {
		for _, row := range rowsByColumn(t, l.call(t, db, FunctionsConfig{}, method, nil)) {
			if text, _ := row["Query"].(string); strings.Contains(text, marker) {
				found = row
				return true
			}
		}
		return false
	}, "%s has no query with %s", method, marker)
	return found
}

// waitFor calls ready until it returns true. Unlike require.Eventually it stays on the goroutine of the test, so ready
// can use require, and never runs after the test has ended.
func waitFor(t *testing.T, ready func() bool, format string, args ...any) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if ready() {
			return
		}
	}
	require.Failf(t, "timeout", format, args...)
}

// hasNotice reports whether a notice names the database for this reason. The server can have more databases, which are
// then in the same notice.
func hasNotice(notices []string, reason missingReason, database string) bool {
	beginning, _, _ := strings.Cut(reason.text, "\x00")
	return slices.ContainsFunc(notices, func(notice string) bool {
		return strings.HasPrefix(notice, beginning) && strings.Contains(notice, database)
	})
}
