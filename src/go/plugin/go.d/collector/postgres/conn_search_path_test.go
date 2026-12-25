// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	checkPathSent = "/* netdata */ " + sessionSearchPathSQL
	beginSent     = "/* netdata */ BEGIN; /* netdata */ SET LOCAL search_path TO pg_catalog, pg_temp"
	commitSent    = "/* netdata */ COMMIT"
	querySent     = "/* netdata */ SELECT 1"
	targetSent    = "select pg_is_in_recovery()" // the driver's own statement
)

func TestCatalogConnector(t *testing.T) {
	const path = "pg_catalog, pg_temp"
	tests := map[string]struct {
		server       *fakeServer
		target       string
		wantSessions []fakeSession
		wantCode     string
		wantErr      string
	}{
		"the server applies the path": {
			server: &fakeServer{
				path:   path,
				source: "client",
			},
			wantSessions: []fakeSession{{path: path, sent: []string{checkPathSent, querySent}}},
		},
		"a pooler refuses the path as a protocol violation": {
			server: &fakeServer{
				refusal: "08P01",
			},
			wantSessions: []fakeSession{
				{path: path},
				{sent: []string{beginSent, commitSent, beginSent, querySent, commitSent}},
			},
		},
		"a pooler refuses the path as an unsupported feature": {
			server: &fakeServer{
				refusal: "0A000",
			},
			wantSessions: []fakeSession{
				{path: path},
				{sent: []string{beginSent, commitSent, beginSent, querySent, commitSent}},
			},
		},
		"a pooler drops the path": {
			server: &fakeServer{
				path:   `"$user", public`,
				source: "default",
			},
			wantSessions: []fakeSession{
				{path: path, sent: []string{checkPathSent, beginSent, commitSent, beginSent, querySent, commitSent}},
			},
		},
		"a pooler sets its own path": {
			server: &fakeServer{
				path:   "app",
				source: "client",
			},
			wantSessions: []fakeSession{
				{path: path, sent: []string{checkPathSent, beginSent, commitSent, beginSent, querySent, commitSent}},
			},
		},
		"the database sets the same path": {
			server: &fakeServer{
				path:   path,
				source: "database",
			},
			wantSessions: []fakeSession{
				{path: path, sent: []string{checkPathSent, beginSent, commitSent, beginSent, querySent, commitSent}},
			},
		},
		"a pooler runs statements on its own backends": {
			server: &fakeServer{
				path:   path,
				source: "client",
				pooled: true,
			},
			wantSessions: []fakeSession{
				{path: path, sent: []string{checkPathSent, beginSent, commitSent, beginSent, querySent, commitSent}},
			},
		},
		"the role cannot read the settings": {
			server: &fakeServer{
				failing: "pg_settings",
				failure: pgproto3.ErrorResponse{
					Severity: "ERROR",
					Code:     "42501",
				},
			},
			wantSessions: []fakeSession{
				{path: path, sent: []string{checkPathSent, beginSent, commitSent, beginSent, querySent, commitSent}},
			},
		},
		"the session ends while it is checked": {
			server: &fakeServer{
				failing: "pg_settings",
				failure: pgproto3.ErrorResponse{
					Severity: "FATAL",
					Code:     "53300",
				},
			},
			wantSessions: []fakeSession{{path: path, sent: []string{checkPathSent}}},
			wantCode:     "53300",
			wantErr:      "reading the search_path of a new session",
		},
		"a pooler refuses transactions": {
			server: &fakeServer{
				refusal: "08P01",
				failing: "BEGIN",
				failure: pgproto3.ErrorResponse{
					Severity: "FATAL",
					Code:     "08P01",
				},
			},
			wantSessions: []fakeSession{{path: path}, {sent: []string{beginSent}}},
			wantCode:     "08P01",
			wantErr:      "setting the search_path in a transaction",
		},
		"the driver checks for a primary": {
			server: &fakeServer{
				path:   path,
				source: "client",
			},
			target: "primary",
			wantSessions: []fakeSession{
				{path: path, sent: []string{beginSent, targetSent, commitSent, checkPathSent, querySent}},
			},
		},
		"the driver checks for a primary, a pooler refuses the path": {
			server: &fakeServer{
				refusal: "08P01",
			},
			target: "primary",
			wantSessions: []fakeSession{
				{path: path},
				{sent: []string{
					beginSent, targetSent, commitSent, beginSent, commitSent, beginSent, querySent, commitSent,
				}},
			},
		},
		"the driver accepts a server it does not prefer": {
			server: &fakeServer{
				path:   path,
				source: "client",
			},
			target: "prefer-standby",
			wantSessions: []fakeSession{
				{path: path, sent: []string{beginSent, targetSent, commitSent}},
				{path: path, sent: []string{beginSent, targetSent, commitSent, checkPathSent, querySent}},
			},
		},
		"the server refuses the connection": {
			server: &fakeServer{
				refusal: "53300",
			},
			wantSessions: []fakeSession{{path: path}},
			wantCode:     "53300",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.DSN = fakeServerDSN(test.server.start(t))
			if test.target != "" {
				c.DSN += "&target_session_attrs=" + test.target
			}
			db, err := c.newConnectionPool()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()

			var got string
			err = db.QueryRowContext(t.Context(), "SELECT 1").Scan(&got)

			if test.wantCode != "" {
				var pgErr *pgconn.PgError
				require.ErrorAs(t, err, &pgErr)
				assert.Equal(t, test.wantCode, pgErr.Code)
				assert.ErrorContains(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, "1", got)
			}
			assert.Equal(t, test.wantSessions, test.server.received())
		})
	}
}

// The setting does not change which of the DSN's servers a session uses.
func TestCatalogConnector_SeveralServers(t *testing.T) {
	const path = "pg_catalog, pg_temp"
	throughPooler := []fakeSession{
		{path: path},
		{sent: []string{beginSent, commitSent, beginSent, querySent, commitSent}},
	}
	tests := map[string]struct {
		servers      []*fakeServer
		wantSessions [][]fakeSession
	}{
		"a pooler, then a server that applies the path": {
			servers:      []*fakeServer{{refusal: "08P01"}, {path: path, source: "client"}},
			wantSessions: [][]fakeSession{throughPooler, {{path: path}}},
		},
		"a server that is starting, then a pooler": {
			servers:      []*fakeServer{{refusal: "57P03", down: true}, {refusal: "08P01"}},
			wantSessions: [][]fakeSession{{{path: path}, {}}, throughPooler},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var addresses []string
			for _, server := range test.servers {
				addresses = append(addresses, server.start(t))
			}
			c := New()
			c.DSN = fakeServerDSN(addresses...)
			db, err := c.newConnectionPool()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()

			var got string
			require.NoError(t, db.QueryRowContext(t.Context(), "SELECT 1").Scan(&got))

			for i, server := range test.servers {
				assert.Equal(t, test.wantSessions[i], server.received(), "server %d", i)
			}
		})
	}
}

// The connection that plans a statement keeps the path of the database, except for the check the driver makes.
func TestConnectDatabase_TargetCheck(t *testing.T) {
	server := &fakeServer{}
	c := New()
	c.DSN = fakeServerDSN(server.start(t)) + "&target_session_attrs=primary"

	conn, err := functionDeps{collector: c}.ConnectDatabase(t.Context(), "shop")
	require.NoError(t, err)
	defer func() { _ = conn.Close(t.Context()) }()

	assert.Equal(t, []fakeSession{{sent: []string{beginSent, targetSent, commitSent}}}, server.received())
}

// The path in the DSN does not replace the collector's.
func TestCatalogConnector_PathInDSN(t *testing.T) {
	server := &fakeServer{
		path:   "pg_catalog, pg_temp",
		source: "client",
	}
	c := New()
	c.DSN = fakeServerDSN(server.start(t)) + "&search_path=app"

	db, err := c.openSecondaryConnection("shop")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	assert.Equal(t, "pg_catalog, pg_temp", server.received()[0].path)
}

func TestLocalPathConn(t *testing.T) {
	failure := errors.New("statement failed")
	run := func(db *sql.DB) error {
		rows, err := db.QueryContext(context.Background(), "SELECT 1")
		if err != nil {
			return err
		}
		return rows.Close()
	}
	tests := map[string]struct {
		failing string
		run     func(*sql.DB) error
		want    []string
		wantErr error
	}{
		"query": {
			run:  run,
			want: []string{beginSent, querySent, commitSent},
		},
		"failed query": {
			failing: "SELECT 1",
			run:     run,
			want:    []string{beginSent, querySent, commitSent},
			wantErr: failure,
		},
		"failed COMMIT after a query": {
			failing: "COMMIT",
			run:     run,
			want:    []string{beginSent, querySent, commitSent},
			wantErr: failure,
		},
		"query without its path": {
			failing: "BEGIN",
			run:     run,
			want:    []string{beginSent},
			wantErr: failure,
		},
		"statement without rows": {
			run: func(db *sql.DB) error {
				_, err := db.Exec("ANALYZE")
				return err
			},
			want: []string{beginSent, "/* netdata */ ANALYZE", commitSent},
		},
		"statements in a transaction, then a query": {
			run: func(db *sql.DB) error {
				tx, err := db.BeginTx(
					context.Background(),
					&sql.TxOptions{
						Isolation: sql.LevelReadCommitted,
						ReadOnly:  true,
					},
				)
				if err != nil {
					return err
				}
				if _, err := tx.Exec("LOCK TABLE stats IN ACCESS SHARE MODE"); err != nil {
					return err
				}
				rows, err := tx.Query("SELECT 1")
				if err != nil {
					return err
				}
				if err := errors.Join(rows.Close(), tx.Rollback()); err != nil {
					return err
				}
				return run(db)
			},
			want: []string{
				"/* netdata */ BEGIN ISOLATION LEVEL READ COMMITTED READ ONLY; " +
					"/* netdata */ SET LOCAL search_path TO pg_catalog, pg_temp",
				"/* netdata */ LOCK TABLE stats IN ACCESS SHARE MODE",
				querySent,
				"/* netdata */ ROLLBACK",
				beginSent, querySent, commitSent,
			},
		},
		"prepared statement": {
			run: func(db *sql.DB) error {
				_, err := db.Prepare("SELECT 1")
				return err
			},
			wantErr: errPrepareNeedsPath,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var sent []string
			session := recordingSession{
				sent:    &sent,
				failing: test.failing,
				failure: failure,
			}
			db := sql.OpenDB(sessionFunc(func() driver.Conn {
				return &localPathConn{
					markedConn: markedConn{session},
				}
			}))
			defer func() { _ = db.Close() }()
			db.SetMaxOpenConns(1)

			assert.ErrorIs(t, test.run(db), test.wantErr)
			assert.Equal(t, test.want, sent)
		})
	}
}

// fakeServer speaks enough of the PostgreSQL protocol to run statements without arguments.
type fakeServer struct {
	// refusal is the SQLSTATE the server refuses a connection with when the startup message sets a search_path, or
	// every connection when the server is down.
	refusal string
	down    bool
	// path and source are the search_path the sessions have.
	path, source string
	// pooled sends the client another process ID than the one of the backend that runs the statements.
	pooled bool
	// failing is a part of the statement that gets failure.
	failing string
	failure pgproto3.ErrorResponse

	mu       sync.Mutex
	sessions []fakeSession
}

// fakeSession is a connection the server received: the search_path of its startup message and its statements.
type fakeSession struct {
	path string
	sent []string
}

// fakeServerDSN returns the DSN that names the servers at the addresses.
func fakeServerDSN(addresses ...string) string {
	return "postgres://netdata@" + strings.Join(addresses, ",") +
		"/metrics?sslmode=disable&default_query_exec_mode=simple_protocol"
}

// start serves connections until the test ends and returns the server's address.
func (s *fakeServer) start(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { s.serve(conn) })
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		wg.Wait()
	})
	return listener.Addr().String()
}

func (s *fakeServer) received() []fakeSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions
}

func (s *fakeServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	backend := pgproto3.NewBackend(conn, conn)
	message, err := backend.ReceiveStartupMessage()
	if err != nil {
		return
	}
	startup, ok := message.(*pgproto3.StartupMessage)
	if !ok {
		return // a cancel request
	}
	path := startup.Parameters["search_path"]
	s.mu.Lock()
	index := len(s.sessions)
	s.sessions = append(s.sessions, fakeSession{
		path: path,
	})
	s.mu.Unlock()
	if s.refusal != "" && (path != "" || s.down) {
		backend.Send(&pgproto3.ErrorResponse{
			Severity: "FATAL",
			Code:     s.refusal,
		})
		_ = backend.Flush()
		return
	}

	pid := uint32(42)
	if s.pooled {
		pid = 7
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.ParameterStatus{
		Name:  "client_encoding",
		Value: "UTF8",
	})
	backend.Send(&pgproto3.ParameterStatus{
		Name:  "standard_conforming_strings",
		Value: "on",
	})
	backend.Send(&pgproto3.BackendKeyData{
		ProcessID: pid,
		SecretKey: make([]byte, 4),
	})
	for status := byte('I'); ; {
		backend.Send(&pgproto3.ReadyForQuery{
			TxStatus: status,
		})
		if backend.Flush() != nil {
			return
		}
		message, err := backend.Receive()
		if err != nil {
			return
		}
		query, ok := message.(*pgproto3.Query)
		if !ok {
			return
		}
		s.mu.Lock()
		s.sessions[index].sent = append(s.sessions[index].sent, query.String)
		s.mu.Unlock()

		switch {
		case s.failing != "" && strings.Contains(query.String, s.failing):
			backend.Send(&s.failure)
			if s.failure.Severity == "FATAL" {
				_ = backend.Flush()
				return
			}
		case strings.Contains(query.String, "pg_settings"):
			sendRow(backend, s.path, s.source, "42")
		case query.String == targetSent:
			sendRow(backend, "f")
		case strings.Contains(query.String, "SELECT"):
			sendRow(backend, "1")
		case strings.Contains(query.String, "BEGIN"):
			status = 'T'
			backend.Send(&pgproto3.CommandComplete{
				CommandTag: []byte("BEGIN"),
			})
			backend.Send(&pgproto3.CommandComplete{
				CommandTag: []byte("SET"),
			})
		default:
			status = 'I'
			backend.Send(&pgproto3.CommandComplete{
				CommandTag: []byte("COMMIT"),
			})
		}
	}
}

func sendRow(backend *pgproto3.Backend, values ...string) {
	const textOID = 25
	var columns []pgproto3.FieldDescription
	var row [][]byte
	for _, value := range values {
		columns = append(
			columns,
			pgproto3.FieldDescription{
				Name:         []byte("value"),
				DataTypeOID:  textOID,
				DataTypeSize: -1,
				TypeModifier: -1,
			},
		)
		row = append(row, []byte(value))
	}
	backend.Send(&pgproto3.RowDescription{
		Fields: columns,
	})
	backend.Send(&pgproto3.DataRow{
		Values: row,
	})
	backend.Send(&pgproto3.CommandComplete{
		CommandTag: []byte("SELECT 1"),
	})
}
