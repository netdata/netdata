// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

func TestCollector_ServerDoesNotAnswer(t *testing.T) {
	const jobTimeout, functionTimeout = 100 * time.Millisecond, 400 * time.Millisecond

	auths := map[string]func(*Config){
		"password":   func(*Config) {},
		"cloud auth": useDefaultAzureAD,
	}

	for name, setAuth := range auths {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.DSN = silentServerDSN(t)
			c.Timeout = confopt.Duration(jobTimeout)
			c.Functions.DeadlockInfo.Timeout = confopt.Duration(functionTimeout)
			setAuth(&c.Config)
			require.NoError(t, c.Init(t.Context()))

			check := make(chan error, 1)
			go func() { check <- c.Check(t.Context()) }()
			require.ErrorIs(t, receive(t, check), context.DeadlineExceeded)

			start := time.Now()
			response := receive(t, requestFunction(t.Context(), c, "deadlock-info"))
			assert.Equal(t, 504, response.Status, response.Message)
			assert.GreaterOrEqual(t, time.Since(start), functionTimeout, "the request keeps its own timeout")

			c.Cleanup(t.Context())
		})
	}
}

// When a connection attempt fails while another request waits, the pool connects again with a context that has no
// deadline. That attempt must end too, or it keeps the only connection of the pool.
func TestCollector_FunctionPoolEndsItsOwnConnectionAttempt(t *testing.T) {
	c := New()
	c.DSN = silentServerDSN(t)
	c.Timeout = confopt.Duration(100 * time.Millisecond)
	require.NoError(t, c.Init(t.Context()))

	eventually := func(condition func() bool) {
		t.Helper()
		require.Eventually(t, condition, 5*time.Second, time.Millisecond)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	connecting := requestFunction(ctx, c, "deadlock-info")
	eventually(func() bool { return c.functionDB.Stats().OpenConnections == 1 })
	waiting := requestFunction(t.Context(), c, "error-info")
	eventually(func() bool { return c.functionDB.Stats().WaitCount == 1 })
	cancel()

	assert.Equal(t, 499, receive(t, connecting).Status)
	assert.Equal(t, 504, receive(t, waiting).Status)
	assert.Zero(t, c.functionDB.Stats().OpenConnections)

	c.Cleanup(t.Context())
}

// silentServerDSN returns the DSN of a server that accepts connections and never answers.
func silentServerDSN(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0") // the system accepts the connections
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	return "sqlserver://netdata:password@" + listener.Addr().String()
}

func requestFunction(ctx context.Context, c *Collector, method string) <-chan *funcapi.FunctionResponse {
	response := make(chan *funcapi.FunctionResponse, 1)
	go func() { response <- c.funcRouter.Handle(ctx, method, nil) }()
	return response
}

// receive fails the test when the result does not come long after every timeout of the test.
func receive[T any](t *testing.T, results <-chan T) T {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(10 * time.Second):
		require.FailNow(t, "still blocked after 10 seconds")
		panic("unreachable")
	}
}
