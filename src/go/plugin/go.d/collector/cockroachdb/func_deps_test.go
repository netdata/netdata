// SPDX-License-Identifier: GPL-3.0-or-later

package cockroachdb

import (
	"context"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

// A Function response shows the connection error.
func TestFuncRouter_ConnectionErrorsDoNotShowPassword(t *testing.T) {
	for name, dsn := range map[string]string{
		"DSN that does not parse":             "host=127.0.0.1 port=1 user=netdata password = sentinel sslmode=bad",
		"password read as a part of the host": "postgres://netdata:sentinel@sentinel@127.0.0.1:1/defaultdb",
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Functions.DSN = dsn

			require.NoError(t, c.Init(t.Context()))
			defer c.Cleanup(t.Context())
			resp := c.funcRouter.Handle(t.Context(), "top-queries", nil)

			require.Equal(t, 503, resp.Status)
			require.Contains(t, resp.Message, "percent-encode special characters")
			assert.NotContains(t, resp.Message, "sentinel")
		})
	}
}

const allowInternals = "SET allow_unsafe_internals = on"

// The pool replaces its connections, and the setting belongs to a session.
func TestCollector_OpenDB_EverySessionCanReadInternals(t *testing.T) {
	node := newSQLNode(t, func(string) pgproto3.BackendMessage {
		return &pgproto3.CommandComplete{}
	})
	c := New()
	c.Functions.DSN = node.dsn()

	db, err := c.openDB(t.Context())
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	db.SetMaxIdleConns(-1) // a new session for every statement
	for range 2 {
		_, err := db.ExecContext(t.Context(), "SELECT 1")
		require.NoError(t, err)
	}

	sessions := node.sessionStatements()
	require.Len(t, sessions, 3)
	for _, statements := range sessions {
		assert.Equal(t, allowInternals, statements[0])
	}
}

func TestCollector_OpenDB_SettingFails(t *testing.T) {
	tests := map[string]struct {
		reply   pgproto3.BackendMessage
		wantErr bool
	}{
		"the version does not have the setting": {
			reply: &pgproto3.ErrorResponse{
				Severity: "ERROR",
				Code:     "42704",
				Message:  `unrecognized configuration parameter "allow_unsafe_internals"`,
			},
		},
		"the connection is lost": {
			wantErr: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			node := newSQLNode(t, func(statement string) pgproto3.BackendMessage {
				if statement == allowInternals {
					return test.reply
				}
				return &pgproto3.CommandComplete{}
			})
			c := New()
			c.Functions.DSN = node.dsn()

			db, err := c.openDB(t.Context())
			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			_, err = db.ExecContext(t.Context(), "SELECT 1")

			require.NoError(t, err)
			assert.Len(t, node.sessionStatements(), 1)
		})
	}
}

// When a connection attempt fails while another request waits, the pool connects again with a context that has no
// deadline. That attempt must end too, or it keeps the only connection of the pool.
func TestCollector_OpenDB_RecoversWhenNodeStopsAnswering(t *testing.T) {
	tests := map[string]string{
		"during the handshake": startup,
		"after the handshake":  allowInternals,
	}

	for name, unanswered := range tests {
		t.Run(name, func(t *testing.T) {
			node := newSQLNode(t, func(string) pgproto3.BackendMessage {
				return &pgproto3.CommandComplete{}
			})
			c := New()
			c.Functions.DSN = node.dsn()
			c.Timeout = confopt.Duration(time.Second)

			db, err := c.openDB(t.Context())
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			db.SetMaxIdleConns(-1) // the next request has to connect

			request := func(ctx context.Context) <-chan error {
				result := make(chan error, 1)
				go func() {
					ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
					defer cancel()
					_, err := db.ExecContext(ctx, "SELECT 1")
					result <- err
				}()
				return result
			}
			eventually := func(condition func() bool) {
				t.Helper()
				require.Eventually(t, condition, 5*time.Second, time.Millisecond)
			}

			node.stopAnswering(unanswered)
			connectingCtx, cancelConnecting := context.WithCancel(t.Context())
			defer cancelConnecting()
			connecting := request(connectingCtx)
			eventually(func() bool { return node.unansweredCount() == 1 })
			waiting := request(t.Context())
			eventually(func() bool { return db.Stats().WaitCount == 1 })
			cancelConnecting()
			require.Error(t, <-connecting)
			eventually(func() bool { return node.unansweredCount() == 2 })
			node.answerAgain()
			require.Error(t, <-waiting)

			assert.NoError(t, <-request(t.Context()))
		})
	}
}

// startup stands for the message that opens a session.
const startup = "startup"

// sqlNode is a server that speaks enough of the PostgreSQL protocol to run statements without arguments.
type sqlNode struct {
	listener net.Listener
	// reply answers a statement. The node closes the connection when it returns nil.
	reply func(statement string) pgproto3.BackendMessage

	stopped chan struct{}

	mu         sync.Mutex
	sessions   [][]string
	silentOn   string // the statement, or startup, that gets no answer
	unanswered int
}

func newSQLNode(t *testing.T, reply func(statement string) pgproto3.BackendMessage) *sqlNode {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	node := &sqlNode{
		listener: listener,
		reply:    reply,
		stopped:  make(chan struct{}),
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { node.serve(conn) })
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		close(node.stopped)
		wg.Wait()
	})
	return node
}

func (n *sqlNode) dsn() string {
	return "postgres://netdata@" + n.listener.Addr().String() + "/defaultdb?sslmode=disable"
}

// sessionStatements returns the statements of every session, in the order they came.
func (n *sqlNode) sessionStatements() [][]string {
	n.mu.Lock()
	defer n.mu.Unlock()
	sessions := make([][]string, 0, len(n.sessions))
	for _, statements := range n.sessions {
		sessions = append(sessions, slices.Clone(statements))
	}
	return sessions
}

// stopAnswering makes the node keep the connection open without an answer when the message comes.
func (n *sqlNode) stopAnswering(message string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.silentOn = message
}

// answerAgain makes the node answer new messages. The ones before stay without an answer.
func (n *sqlNode) answerAgain() { n.stopAnswering("") }

func (n *sqlNode) unansweredCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.unanswered
}

func (n *sqlNode) isSilentOn(message string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.silentOn != message {
		return false
	}
	n.unanswered++
	return true
}

func (n *sqlNode) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()

	backend := pgproto3.NewBackend(conn, conn)
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	if n.isSilentOn(startup) {
		<-n.stopped
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})

	n.mu.Lock()
	session := len(n.sessions)
	n.sessions = append(n.sessions, nil)
	n.mu.Unlock()

	for {
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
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

		n.mu.Lock()
		n.sessions[session] = append(n.sessions[session], query.String)
		n.mu.Unlock()

		if n.isSilentOn(query.String) {
			<-n.stopped
			return
		}
		reply := n.reply(query.String)
		if reply == nil {
			return
		}
		backend.Send(reply)
	}
}
