// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	beginSent  = "BEGIN /* netdata */; SET /* netdata */ LOCAL search_path TO pg_catalog, pg_temp"
	commitSent = "COMMIT /* netdata */"
	setSent    = "SET /* netdata */ search_path TO pg_catalog, pg_temp"
	querySent  = "SELECT /* netdata */ 1"
	targetSent = "select pg_is_in_recovery()" // the driver's own statement
)

var (
	backendSent   = markStatement(backendSQL)
	checkPathSent = markStatement(sessionSearchPathSQL)
)

func TestCatalogConnector(t *testing.T) {
	inTransaction := []string{beginSent, commitSent, beginSent, querySent, commitSent}
	readBackInVain := append([]string{backendSent, setSent, checkPathSent}, inTransaction...)
	tests := map[string]struct {
		server       *fakeServer
		target       string
		wantSessions []fakeSession
		wantCode     string
		wantErr      string
	}{
		"the session keeps the path": {
			server:       &fakeServer{},
			wantSessions: []fakeSession{{sent: []string{backendSent, setSent, checkPathSent, querySent}}},
		},
		"another backend than the one of the connection answers": {
			server:       &fakeServer{pooled: true},
			wantSessions: []fakeSession{{sent: append([]string{backendSent}, inTransaction...)}},
		},
		"a pooler passes on the process ID of a backend that is older than the connection": {
			server:       &fakeServer{backendAge: "3600.5"},
			wantSessions: []fakeSession{{sent: append([]string{backendSent}, inTransaction...)}},
		},
		"the role cannot read its session": {
			server: &fakeServer{
				failing: "pg_stat_activity",
				failure: pgproto3.ErrorResponse{Severity: "ERROR", Code: "42501"},
			},
			wantSessions: []fakeSession{{sent: append([]string{backendSent}, inTransaction...)}},
		},
		"a pooler resets the session after a transaction": {
			server:       &fakeServer{settings: []string{`"$user", public`, "default", backendPID}},
			wantSessions: []fakeSession{{sent: readBackInVain}},
		},
		"a pooler resets the session, and the database sets the same path": {
			server:       &fakeServer{settings: []string{"pg_catalog, pg_temp", "database", backendPID}},
			wantSessions: []fakeSession{{sent: readBackInVain}},
		},
		"a later transaction runs on another backend": {
			server:       &fakeServer{settings: []string{"pg_catalog, pg_temp", "session", "43"}},
			wantSessions: []fakeSession{{sent: readBackInVain}},
		},
		"the role cannot read the settings": {
			server: &fakeServer{
				failing: "pg_settings",
				failure: pgproto3.ErrorResponse{Severity: "ERROR", Code: "42501"},
			},
			wantSessions: []fakeSession{{sent: readBackInVain}},
		},
		"the session ends before it has the path": {
			server: &fakeServer{
				failing: backendSent,
				failure: pgproto3.ErrorResponse{Severity: "FATAL", Code: "57P01"},
			},
			wantSessions: []fakeSession{{sent: []string{backendSent}}},
			wantCode:     "57P01",
			wantErr:      "setting the search_path of a new session",
		},
		"the server refuses to set the path": {
			server: &fakeServer{
				failing: setSent,
				failure: pgproto3.ErrorResponse{Severity: "ERROR", Code: "42501"},
			},
			wantSessions: []fakeSession{{sent: []string{backendSent, setSent}}},
			wantCode:     "42501",
			wantErr:      "setting the search_path of a new session",
		},
		"the session ends while its path is read": {
			server: &fakeServer{
				failing: "pg_settings",
				failure: pgproto3.ErrorResponse{Severity: "FATAL", Code: "53300"},
			},
			wantSessions: []fakeSession{{sent: []string{backendSent, setSent, checkPathSent}}},
			wantCode:     "53300",
			wantErr:      "setting the search_path of a new session",
		},
		"a pooler refuses transactions": {
			server: &fakeServer{
				pooled:  true,
				failing: "BEGIN",
				failure: pgproto3.ErrorResponse{Severity: "FATAL", Code: "08P01"},
			},
			wantSessions: []fakeSession{{sent: []string{backendSent, beginSent}}},
			wantCode:     "08P01",
			wantErr:      "setting the search_path in a transaction",
		},
		"the driver checks for a primary": {
			server: &fakeServer{},
			target: "primary",
			wantSessions: []fakeSession{
				{sent: []string{beginSent, targetSent, commitSent, backendSent, setSent, checkPathSent, querySent}},
			},
		},
		"the driver checks for a primary through a pooler": {
			server: &fakeServer{pooled: true},
			target: "primary",
			wantSessions: []fakeSession{
				{sent: append([]string{beginSent, targetSent, commitSent, backendSent}, inTransaction...)},
			},
		},
		"the driver accepts a server it does not prefer": {
			server: &fakeServer{},
			target: "prefer-standby",
			wantSessions: []fakeSession{
				{sent: []string{beginSent, targetSent, commitSent}},
				{sent: []string{beginSent, targetSent, commitSent, backendSent, setSent, checkPathSent, querySent}},
			},
		},
		"the server refuses the connection": {
			server:       &fakeServer{refusal: "53300"},
			wantSessions: []fakeSession{{}},
			wantCode:     "53300",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := queryThroughPool(t, fakeServerDSN(test.target, test.server.start(t)))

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

// Every server is asked once, in the order of the DSN, so a slow one takes its time once.
func TestCatalogConnector_SeveralServers(t *testing.T) {
	pinned := []fakeSession{{sent: []string{backendSent, setSent, checkPathSent, querySent}}}
	throughPooler := []fakeSession{{sent: []string{backendSent, beginSent, commitSent, beginSent, querySent, commitSent}}}
	tests := map[string]struct {
		servers      []*fakeServer
		wantSessions [][]fakeSession
	}{
		"a pooler, then a server": {
			servers:      []*fakeServer{{pooled: true}, {}},
			wantSessions: [][]fakeSession{throughPooler, nil},
		},
		"a pooler, then a server that does not answer": {
			servers:      []*fakeServer{{pooled: true}, {silent: 10 * time.Second}},
			wantSessions: [][]fakeSession{throughPooler, nil},
		},
		"a server that fails late, then a pooler": {
			servers:      []*fakeServer{{silent: 100 * time.Millisecond}, {pooled: true}},
			wantSessions: [][]fakeSession{{{}}, throughPooler},
		},
		"a server that fails late, a pooler, then a server that does not answer": {
			servers:      []*fakeServer{{silent: 100 * time.Millisecond}, {pooled: true}, {silent: 10 * time.Second}},
			wantSessions: [][]fakeSession{{{}}, throughPooler, nil},
		},
		"a server that is starting, then a pooler": {
			servers:      []*fakeServer{{refusal: "57P03"}, {pooled: true}},
			wantSessions: [][]fakeSession{{{}}, throughPooler},
		},
		"a server that is starting, then a server": {
			servers:      []*fakeServer{{refusal: "57P03"}, {}},
			wantSessions: [][]fakeSession{{{}}, pinned},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var addresses []string
			for _, server := range test.servers {
				addresses = append(addresses, server.start(t))
			}

			_, err := queryThroughPool(t, fakeServerDSN("", addresses...))
			require.NoError(t, err)

			for i, server := range test.servers {
				assert.Equal(t, test.wantSessions[i], server.received(), "server %d", i)
			}
		})
	}
}

// The collector uses the server that the driver selects for the same DSN.
func TestCatalogConnector_SameServerAsDriver(t *testing.T) {
	kinds := map[string]func() *fakeServer{
		"primary":           func() *fakeServer { return &fakeServer{} },
		"standby":           func() *fakeServer { return &fakeServer{standby: true} },
		"pooler of primary": func() *fakeServer { return &fakeServer{pooled: true} },
		"pooler of standby": func() *fakeServer { return &fakeServer{pooled: true, standby: true} },
		"starting":          func() *fakeServer { return &fakeServer{refusal: "57P03"} },
		"refuses the login": func() *fakeServer { return &fakeServer{refusal: "28P01"} },
	}
	for _, target := range []string{"any", "primary", "standby", "prefer-standby"} {
		for first, newFirst := range kinds {
			for second, newSecond := range kinds {
				t.Run(target+": "+first+", "+second, func(t *testing.T) {
					servers := []*fakeServer{newFirst(), newSecond()}
					dsn := fakeServerDSN(target, servers[0].start(t), servers[1].start(t))
					answering := func(query string) int {
						return slices.IndexFunc(servers, func(server *fakeServer) bool {
							return slices.ContainsFunc(server.received(), func(session fakeSession) bool {
								return slices.Contains(session.sent, query)
							})
						})
					}

					driverDB, err := sql.Open("pgx", dsn)
					require.NoError(t, err)
					defer func() { _ = driverDB.Close() }()
					var one string
					driverErr := driverDB.QueryRowContext(t.Context(), "SELECT 1").Scan(&one)
					_, err = queryThroughPool(t, dsn)

					assert.Equal(t, driverErr == nil, err == nil, "driver: %v, collector: %v", driverErr, err)
					assert.Equal(t, answering("SELECT 1"), answering(querySent))
				})
			}
		}
	}
}

// The connection that plans a statement keeps the path of the database, except for the check the driver makes.
func TestConnectDatabase_TargetCheck(t *testing.T) {
	server := &fakeServer{}
	c := New()
	c.DSN = fakeServerDSN("primary", server.start(t))

	conn, err := functionDeps{collector: c}.ConnectDatabase(t.Context(), "shop")
	require.NoError(t, err)
	defer func() { _ = conn.Close(t.Context()) }()

	assert.Equal(t, []fakeSession{{sent: []string{beginSent, targetSent, commitSent}}}, server.received())
}

// The path in the DSN does not replace the collector's, and it does not reach a pooler, which could refuse it.
func TestCatalogConnector_PathInDSN(t *testing.T) {
	server := &fakeServer{pooled: true}
	c := New()
	c.DSN = fakeServerDSN("", server.start(t)) + "&search_path=app"

	db, err := c.openSecondaryConnection("shop")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	sessions := server.received()
	require.Len(t, sessions, 1)
	assert.Empty(t, sessions[0].path)
}

// queryThroughPool runs a query in the pool the collector opens for dsn.
func queryThroughPool(t *testing.T, dsn string) (string, error) {
	t.Helper()
	c := New()
	c.DSN = dsn
	db, err := c.newConnectionPool()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	var got string
	err = db.QueryRowContext(t.Context(), "SELECT 1").Scan(&got)
	return got, err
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
			failing: querySent,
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
			want: []string{beginSent, "ANALYZE /* netdata */", commitSent},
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
				"BEGIN /* netdata */ ISOLATION LEVEL READ COMMITTED READ ONLY; " +
					"SET /* netdata */ LOCAL search_path TO pg_catalog, pg_temp",
				"LOCK /* netdata */ TABLE stats IN ACCESS SHARE MODE",
				querySent,
				"ROLLBACK /* netdata */",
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

// backendPID is the process ID of the backend that runs the statements of a fakeServer.
const backendPID = "42"

// fakeServer speaks enough of the PostgreSQL protocol to run statements without arguments.
type fakeServer struct {
	// pooled makes the server a pooler such as PgBouncer: it sends clients a process ID of its own, and refuses a
	// startup message that sets a search_path.
	pooled bool
	// backendAge is how long the backend has run, in seconds. The default is "0".
	backendAge string
	// standby is the answer to the check the driver makes for target_session_attrs.
	standby bool
	// settings is the row that pg_settings has for search_path once a session has set it: the setting, its source and
	// the process ID of the backend. The default is the one of a session that keeps the collector's path.
	settings []string
	// failing is a part of the statement that gets failure.
	failing string
	failure pgproto3.ErrorResponse
	// refusal is the SQLSTATE the server refuses every connection with.
	refusal string
	// silent is how long the server keeps a connection without an answer before it closes it.
	silent time.Duration

	mu       sync.Mutex
	sessions []fakeSession
}

// fakeSession is a connection the server received: the search_path of its startup message and its statements.
type fakeSession struct {
	path string
	sent []string
}

// fakeServerDSN returns the DSN that names the servers at the addresses, with target as target_session_attrs.
func fakeServerDSN(target string, addresses ...string) string {
	dsn := "postgres://netdata@" + strings.Join(addresses, ",") +
		"/metrics?sslmode=disable&default_query_exec_mode=simple_protocol"
	if target != "" {
		dsn += "&target_session_attrs=" + target
	}
	return dsn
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
	if s.silent > 0 {
		_ = conn.SetReadDeadline(time.Now().Add(s.silent))
		_, _ = conn.Read(make([]byte, 1)) // until then, or until the client gives up
		return
	}
	refusal := s.refusal
	if s.pooled && path != "" {
		refusal = "08P01"
	}
	if refusal != "" {
		backend.Send(&pgproto3.ErrorResponse{
			Severity: "FATAL",
			Code:     refusal,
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
			settings := s.settings
			if settings == nil {
				settings = []string{"pg_catalog, pg_temp", "session", backendPID}
			}
			sendRow(backend, settings...)
		case query.String == backendSent:
			sendRow(backend, backendPID, cmp.Or(s.backendAge, "0"))
		case query.String == targetSent && s.standby:
			sendRow(backend, "t")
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
