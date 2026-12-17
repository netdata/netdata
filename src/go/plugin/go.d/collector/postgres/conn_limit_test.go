// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
)

// When a request loses its connection while another one waits, the pool connects for the waiting one with a context
// that has no deadline. That attempt must end too, or it keeps the only connection of the pool.
func TestCollector_PoolsRecoverWhenServerStopsAnswering(t *testing.T) {
	tests := map[string]struct {
		pool func(c *Collector) *sql.DB
		// interrupted is a Function request that loses its connection after the server stops answering.
		interrupted func(ctx context.Context, c *Collector, server *pgServer)
		request     func(ctx context.Context, c *Collector) error
	}{
		"metrics connection, while a Function opens it": {
			pool: func(c *Collector) *sql.DB { return c.db },
			interrupted: func(ctx context.Context, c *Collector, server *pgServer) {
				c.functionConns.metrics.Store(c.db) // it holds no session, so Functions use it
				server.silent.Store(true)
				_, _, _ = functionDeps{collector: c}.Conn(ctx)
			},
			request: func(_ context.Context, c *Collector) error { return c.ping(c.db) },
		},
		"Function connection, while Query Plan reads the statistics view": {
			pool: func(c *Collector) *sql.DB { return c.functionConns.pool },
			interrupted: func(ctx context.Context, c *Collector, server *pgServer) {
				conn, err := functionDeps{collector: c}.PrivateConn(ctx)
				if !assert.NoError(t, err) {
					return
				}
				defer func() { _ = conn.Close() }()
				tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
				if !assert.NoError(t, err) {
					return
				}
				defer func() { _ = tx.Rollback() }()
				server.silent.Store(true)
				_, _ = tx.ExecContext(ctx, "SELECT 1")
			},
			request: func(ctx context.Context, c *Collector) error {
				conn, err := functionDeps{collector: c}.PrivateConn(ctx)
				if err != nil {
					return err
				}
				return conn.Close()
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			server := newPGServer(t)
			c := New()
			c.DSN = server.dsn()
			c.Timeout = confopt.Duration(time.Second)
			require.NoError(t, c.Init(t.Context()))
			defer c.Cleanup(context.Background())
			var err error
			c.db, err = c.newConnectionPool()
			require.NoError(t, err)

			eventually := func(condition func() bool, msg string) {
				t.Helper()
				require.Eventually(t, condition, 5*time.Second, time.Millisecond, msg)
			}

			var wg sync.WaitGroup
			defer wg.Wait()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			wg.Go(func() { test.interrupted(ctx, c, server) })
			eventually(func() bool { return server.unanswered.Load() == 1 }, "the server stops answering")
			wg.Go(func() { assert.Error(t, test.request(ctx, c)) })
			eventually(func() bool { return test.pool(c).Stats().WaitCount == 1 }, "the next request waits")
			server.drop <- struct{}{}
			eventually(func() bool { return server.unanswered.Load() == 2 }, "the pool connects for the waiting request")

			server.silent.Store(false)
			eventually(func() bool {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				return test.request(ctx, c) == nil
			}, "requests succeed when the server answers again")
		})
	}
}

// The limit covers the Azure AD token request too. A request keeps its own deadline: a Function can have a longer
// timeout than the job.
func TestCollector_ConnectionAttemptLimit(t *testing.T) {
	const jobTimeout, requestTimeout = 2 * time.Second, 10 * time.Second
	tests := map[string]struct {
		hasDeadline bool
		want        time.Duration
	}{
		"attempt without a deadline":        {want: jobTimeout},
		"attempt with a request's deadline": {hasDeadline: true, want: requestTimeout},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				provider, err := cloudauth.NewTokenProvider(fakeAADTokenCredential{
					getToken: func(ctx context.Context, _ policy.TokenRequestOptions) (azcore.AccessToken, error) {
						<-ctx.Done()
						return azcore.AccessToken{}, ctx.Err()
					},
				}, []string{"scope"}, time.Minute)
				require.NoError(t, err)
				c := New()
				c.Timeout = confopt.Duration(jobTimeout)
				c.CloudAuth.Provider = cloudauth.ProviderAzureAD
				c.azureTokenProvider = provider
				db, err := c.newConnectionPool()
				require.NoError(t, err)
				defer func() { _ = db.Close() }()

				ctx := context.Background()
				if test.hasDeadline {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, requestTimeout)
					defer cancel()
				}
				start := time.Now()
				err = db.PingContext(ctx)

				require.ErrorIs(t, err, context.DeadlineExceeded)
				assert.Equal(t, test.want, time.Since(start))
			})
		})
	}
}

// pgServer is a PostgreSQL server that runs every statement without a result.
type pgServer struct {
	listener net.Listener
	stopped  chan struct{}
	// silent makes the server keep its connections open without an answer. One left without an answer never gets it.
	silent     atomic.Bool
	unanswered atomic.Int32
	// drop closes one connection left without an answer.
	drop chan struct{}
}

func newPGServer(t *testing.T) *pgServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &pgServer{
		listener: listener,
		stopped:  make(chan struct{}),
		drop:     make(chan struct{}),
	}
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
		close(s.stopped)
		wg.Wait()
	})
	return s
}

func (s *pgServer) dsn() string {
	return fmt.Sprintf("postgres://netdata@%s/postgres?sslmode=disable", s.listener.Addr())
}

func (s *pgServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()

	backend := pgproto3.NewBackend(conn, conn)
	msg, err := backend.ReceiveStartupMessage()
	if err != nil {
		return
	}
	if _, ok := msg.(*pgproto3.StartupMessage); !ok {
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	for {
		if s.silent.Load() {
			s.unanswered.Add(1)
			select {
			case <-s.drop:
			case <-s.stopped:
			}
			return
		}
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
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
