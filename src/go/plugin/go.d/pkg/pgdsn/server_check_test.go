// SPDX-License-Identifier: GPL-3.0-or-later

package pgdsn

import (
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerCheck_UsesBuiltInFunctions(t *testing.T) {
	const (
		recovery       = "select pg_catalog.pg_is_in_recovery()"
		readOnly       = "show transaction_read_only"
		begin          = "BEGIN; SET LOCAL search_path = pg_catalog, pg_temp"
		driverRecovery = "select pg_is_in_recovery()"
		commit         = "COMMIT"
	)
	for name, test := range map[string]struct {
		target   string
		standby  bool
		refused  string // the server refuses statements with this text
		wantSent []string
		wantErr  error
		wantCode string
	}{
		"any": {
			target: "any",
		},
		"primary, found": {
			target:   "primary",
			wantSent: []string{recovery},
		},
		"primary, standby found": {
			target:   "primary",
			standby:  true,
			wantSent: []string{recovery},
			wantErr:  pgconn.ErrStandbyConnection,
		},
		"primary, the check fails": {
			target:   "primary",
			refused:  "pg_is_in_recovery",
			wantSent: []string{recovery},
			wantCode: "08P01",
		},
		"standby, found": {
			target:   "standby",
			standby:  true,
			wantSent: []string{recovery},
		},
		"standby, primary found": {
			target:   "standby",
			wantSent: []string{recovery},
			wantErr:  pgconn.ErrPrimaryConnection,
		},
		"read-write": {
			target:   "read-write",
			wantSent: []string{readOnly},
		},
		"read-only": {
			target:   "read-only",
			wantSent: []string{readOnly},
			wantErr:  pgconn.ErrReadWriteConnection,
		},
		"prefer-standby, found": {
			target:   "prefer-standby",
			standby:  true,
			wantSent: []string{begin, driverRecovery, commit},
		},
		"prefer-standby, only a primary found": {
			target: "prefer-standby",
			// The driver tries every server first, and then takes one that it does not prefer.
			wantSent: []string{begin, driverRecovery, commit, begin, driverRecovery, commit},
		},
		"prefer-standby, the path cannot be set": {
			target:   "prefer-standby",
			refused:  "BEGIN",
			wantSent: []string{begin},
			wantCode: "08P01",
		},
		"prefer-standby, the check fails": {
			target:   "prefer-standby",
			refused:  "pg_is_in_recovery",
			wantSent: []string{begin, driverRecovery, commit},
			wantCode: "08P01",
		},
		"prefer-standby, the transaction cannot end": {
			target:   "prefer-standby",
			refused:  "COMMIT",
			wantSent: []string{begin, driverRecovery, commit, begin, driverRecovery, commit},
			wantCode: "08P01",
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := startFakeServer(t, test.standby, test.refused)
			dsn := "postgres://netdata@" + server.addr + "/app?sslmode=disable&target_session_attrs=" + test.target
			connector, err := OpenConnector(dsn)
			require.NoError(t, err)

			conn, err := connector.Connect(t.Context())

			if err == nil {
				assert.Equal(t, byte('I'), conn.(*stdlib.Conn).Conn().PgConn().TxStatus())
				require.NoError(t, conn.Close())
			}
			if test.wantErr == nil && test.wantCode == "" {
				require.NoError(t, err)
			}
			if test.wantErr != nil {
				assert.ErrorIs(t, err, test.wantErr)
			}
			if test.wantCode != "" {
				var pgErr *pgconn.PgError
				require.ErrorAs(t, err, &pgErr)
				assert.Equal(t, test.wantCode, pgErr.Code)
			}
			assert.Equal(t, test.wantSent, server.statements())
		})
	}
}

func TestParseConfig_ServerCheckUsesBuiltInFunctions(t *testing.T) {
	server := startFakeServer(t, false, "")
	cfg, err := ParseConfig("postgres://netdata@" + server.addr + "/app?sslmode=disable&target_session_attrs=primary")
	require.NoError(t, err)

	conn, err := pgx.ConnectConfig(t.Context(), cfg)

	require.NoError(t, err)
	require.NoError(t, conn.Close(t.Context()))
	assert.Equal(t, []string{"select pg_catalog.pg_is_in_recovery()"}, server.statements())
}

// fakeServer accepts every login and records the statements it gets.
type fakeServer struct {
	addr    string
	standby bool
	refused string

	mu   sync.Mutex
	sent []string
}

func startFakeServer(t *testing.T, standby bool, refused string) *fakeServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &fakeServer{
		addr:    listener.Addr().String(),
		standby: standby,
		refused: refused,
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				defer func() { _ = conn.Close() }()
				server.serve(pgproto3.NewBackend(conn, conn))
			})
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		wg.Wait()
	})
	return server
}

func (s *fakeServer) statements() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent
}

func (s *fakeServer) serve(backend *pgproto3.Backend) {
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}})
	status := byte('I')
	for {
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: status})
		if err := backend.Flush(); err != nil {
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
		status = s.answer(backend, query.String, status)
	}
}

// answer responds to a statement and returns the new transaction status.
func (s *fakeServer) answer(backend *pgproto3.Backend, query string, status byte) byte {
	s.mu.Lock()
	s.sent = append(s.sent, query)
	s.mu.Unlock()

	switch {
	case s.refused != "" && strings.Contains(query, s.refused):
		backend.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "08P01", Message: "refused"})
		if status == 'T' {
			return 'E'
		}
		return status
	case strings.HasPrefix(query, "BEGIN"):
		backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SET")})
		return 'T'
	case query == "COMMIT":
		backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("COMMIT")})
		return 'I'
	default:
		value := "f"
		switch {
		case strings.HasPrefix(query, "show"):
			value = "off"
		case s.standby:
			value = "t"
		}
		backend.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("value"), DataTypeOID: 16}}})
		backend.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(value)}})
		backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		return status
	}
}
