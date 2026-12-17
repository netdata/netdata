// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// The timeout of a Function can be longer than the job timeout.
const (
	testJobTimeout   = time.Second
	testQueryTimeout = 5 * time.Second
)

// When a connection attempt fails while another request waits, the pool connects again with a context that has no
// deadline. That attempt must end too, or it keeps the only connection of the pool.
func TestFuncRouter_RecoversWhenServerStopsAnswering(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, request := newRunningQueries(t)

		connecting := request()
		synctest.Wait()
		waiting := request()
		synctest.Wait()
		require.Equal(t, 1, server.unanswered(), "one request connects, the other one waits for it")

		start := time.Now()
		server.dropUnanswered()
		synctest.Wait()
		require.Equal(t, 1, server.unanswered(), "the pool connects for the waiting request")
		server.setSilent(false)

		assert.Equal(t, 500, (<-connecting).Status)
		assert.Equal(t, 500, (<-waiting).Status)
		assert.Equal(t, testJobTimeout, time.Since(start), "duration of the attempt of the pool")
		resp := <-request()
		assert.Equal(t, 200, resp.Status, resp.Message)
	})
}

func TestFuncRouter_ConnectingRequestKeepsItsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, request := newRunningQueries(t)

		start := time.Now()
		resp := <-request()

		assert.Equal(t, 504, resp.Status, resp.Message)
		assert.Equal(t, testQueryTimeout, time.Since(start))
	})
}

// newRunningQueries returns a server that stopped answering and a function that requests Running Queries from it. The
// next request has to connect.
func newRunningQueries(t *testing.T) (*ysqlServer, func() <-chan *funcapi.FunctionResponse) {
	t.Helper()
	server := &ysqlServer{}
	c := New()
	c.Timeout = confopt.Duration(testJobTimeout)
	c.Functions.DSN = server.register(t)
	c.Functions.RunningQueries.Timeout = confopt.Duration(testQueryTimeout)
	router := newFuncRouter(c)
	t.Cleanup(func() { router.Cleanup(context.Background()) })

	request := func() <-chan *funcapi.FunctionResponse {
		result := make(chan *funcapi.FunctionResponse, 1)
		go func() { result <- router.Handle(t.Context(), runningQueriesMethodID, nil) }()
		return result
	}

	resp := <-request()
	require.Equal(t, 200, resp.Status, resp.Message)
	time.Sleep(time.Hour) // longer than the maximum lifetime of a connection
	server.setSilent(true)
	return server, request
}

// ysqlServer speaks enough of the PostgreSQL protocol to run statements that return no rows.
type ysqlServer struct {
	mu sync.Mutex
	// silent makes the server accept new connections and never answer them.
	silent          bool
	unansweredConns []net.Conn
}

// register returns a DSN whose connections go to the server.
func (s *ysqlServer) register(t *testing.T) string {
	t.Helper()
	cfg, err := pgx.ParseConfig("postgres://netdata@127.0.0.1/yugabyte?sslmode=disable")
	require.NoError(t, err)
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go s.serve(server)
		return client, nil
	}
	dsn := stdlib.RegisterConnConfig(cfg)
	t.Cleanup(func() { stdlib.UnregisterConnConfig(dsn) })
	return dsn
}

func (s *ysqlServer) setSilent(silent bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.silent = silent
}

// leaveUnanswered reports whether the server is silent, and then remembers the connection.
func (s *ysqlServer) leaveUnanswered(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.silent {
		return false
	}
	s.unansweredConns = append(s.unansweredConns, conn)
	return true
}

func (s *ysqlServer) unanswered() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.unansweredConns)
}

func (s *ysqlServer) dropUnanswered() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, conn := range s.unansweredConns {
		_ = conn.Close()
	}
	s.unansweredConns = nil
}

func (s *ysqlServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()

	backend := pgproto3.NewBackend(conn, conn)
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	if s.leaveUnanswered(conn) {
		_, _ = io.Copy(io.Discard, conn) // until one side closes the connection
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.ParameterStatus{
		Name:  "standard_conforming_strings",
		Value: "on",
	})
	backend.Send(&pgproto3.ParameterStatus{
		Name:  "client_encoding",
		Value: "UTF8",
	})
	for {
		backend.Send(&pgproto3.ReadyForQuery{
			TxStatus: 'I',
		})
		if err := backend.Flush(); err != nil {
			return
		}
		msg, err := backend.Receive()
		if err != nil {
			return
		}
		if _, ok := msg.(*pgproto3.Query); !ok {
			return
		}
		backend.Send(&pgproto3.CommandComplete{})
	}
}
