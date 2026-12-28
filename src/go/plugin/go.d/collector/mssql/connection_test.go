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

func TestCollector_ConnectionErrorsDoNotShowPassword(t *testing.T) {
	tests := map[string]struct {
		dsn       string
		wantError string
	}{
		"server is down": {
			dsn:       "sqlserver://netdata:sentinel@127.0.0.1:1?database=master",
			wantError: "dial tcp 127.0.0.1:1",
		},
		"malformed DSN": {
			dsn:       "sqlserver://netdata:abc@sentinel/xyz@127.0.0.1:1",
			wantError: "the DSN looks malformed",
		},
	}

	auths := map[string]func(*Config){
		"password":   func(*Config) {},
		"cloud auth": useDefaultAzureAD,
	}

	for name, test := range tests {
		for authName, setAuth := range auths {
			t.Run(name+", "+authName, func(t *testing.T) {
				c := New()
				defer c.Cleanup(t.Context())
				c.DSN = test.dsn
				c.Timeout = confopt.Duration(time.Second)
				setAuth(&c.Config)
				require.NoError(t, c.Init(t.Context()))

				response := callFunction(t.Context(), c.funcRouter, "deadlock-info")
				assert.NotContains(t, response.Message, "sentinel")
				assert.Contains(t, response.Message, test.wantError)

				err := c.Check(t.Context())
				require.ErrorContains(t, err, test.wantError)
				assert.NotContains(t, err.Error(), "sentinel")
			})
		}
	}
}

// The server accepts the connection and never answers.
func TestCollector_ServerDoesNotAnswer(t *testing.T) {
	const jobTimeout, functionTimeout = 100 * time.Millisecond, 400 * time.Millisecond

	auths := map[string]func(*Config){
		"password":   func(*Config) {},
		"cloud auth": useDefaultAzureAD,
	}

	for name, setAuth := range auths {
		t.Run(name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0") // the system accepts the connections
			require.NoError(t, err)
			defer func() { _ = listener.Close() }()
			c := New()
			c.DSN = "sqlserver://netdata:password@" + listener.Addr().String()
			c.Timeout = confopt.Duration(jobTimeout)
			c.Functions.DeadlockInfo.Timeout = confopt.Duration(functionTimeout)
			setAuth(&c.Config)
			require.NoError(t, c.Init(t.Context()))

			err = requireResult(t, func() error { return c.Check(t.Context()) })
			require.ErrorIs(t, err, context.DeadlineExceeded)

			start := time.Now()
			response := requireResult(t, func() *funcapi.FunctionResponse {
				return callFunction(t.Context(), c.funcRouter, "deadlock-info")
			})
			assert.Equal(t, 504, response.Status, response.Message)
			assert.GreaterOrEqual(t, time.Since(start), functionTimeout, "the request keeps its own timeout")

			c.Cleanup(t.Context())
		})
	}
}

// requireResult fails the test when call is still blocked long after every timeout of the test.
func requireResult[T any](t *testing.T, call func() T) T {
	t.Helper()
	result := make(chan T, 1)
	go func() { result <- call() }()
	select {
	case r := <-result:
		return r
	case <-time.After(10 * time.Second):
		require.FailNow(t, "still blocked after 10 seconds")
		panic("unreachable")
	}
}
