// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/redis/redisfunc"
)

const (
	handshake      = "hello"
	slowLogCommand = "slowlog get -1"
)

func TestCollector_TopQueriesTimeout(t *testing.T) {
	const never = time.Minute

	tests := map[string]struct {
		jobTimeout      time.Duration
		functionTimeout time.Duration
		slowCommand     string // prefix
		replyAfter      time.Duration
		wantStatus      int
		wantRequests    int
	}{
		"shorter than the job timeout": {
			jobTimeout:      10 * time.Second,
			functionTimeout: 100 * time.Millisecond,
			slowCommand:     slowLogCommand,
			replyAfter:      never,
			wantStatus:      504,
			wantRequests:    1,
		},
		"shorter than the job timeout, no answer to the handshake": {
			jobTimeout:      10 * time.Second,
			functionTimeout: 100 * time.Millisecond,
			slowCommand:     handshake,
			replyAfter:      never,
			wantStatus:      504,
		},
		"longer than the job timeout": {
			jobTimeout:      200 * time.Millisecond,
			functionTimeout: 10 * time.Second,
			slowCommand:     slowLogCommand,
			replyAfter:      500 * time.Millisecond,
			wantStatus:      200,
			wantRequests:    1,
		},
		"not set": {
			jobTimeout:   200 * time.Millisecond,
			slowCommand:  slowLogCommand,
			replyAfter:   never,
			wantStatus:   504,
			wantRequests: 1,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			server := newFakeServer(t, func(command string) string {
				if strings.HasPrefix(command, test.slowCommand) {
					select {
					case <-time.After(test.replyAfter):
					case <-t.Context().Done():
					}
				}
				return ""
			})
			c := newFakeServerCollector(t, server, test.jobTimeout, test.functionTimeout)

			startedAt := time.Now()
			resp := topQueries(t.Context(), c)

			assert.Equal(t, test.wantStatus, resp.Status, resp.Message)
			assert.Less(t, time.Since(startedAt), 5*time.Second)
			assert.Equal(t, test.wantRequests, server.count(slowLogCommand), "requests")
		})
	}
}

func TestCollector_TopQueriesCancel(t *testing.T) {
	tests := map[string]struct {
		slowCommand string // prefix
	}{
		"during the handshake": {slowCommand: handshake},
		"during the request":   {slowCommand: slowLogCommand},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			requested := make(chan struct{})
			noteRequest := sync.OnceFunc(func() { close(requested) })
			server := newFakeServer(t, func(command string) string {
				if strings.HasPrefix(command, test.slowCommand) {
					noteRequest()
					<-t.Context().Done()
				}
				return ""
			})
			c := newFakeServerCollector(t, server, 10*time.Second, 10*time.Second)

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				topQueries(ctx, c)
			}()
			<-requested
			cancel()

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the request continues after its cancellation")
			}
		})
	}
}

func TestCollector_CollectDuringTopQueries(t *testing.T) {
	const requests = 2

	requested, answer := make(chan struct{}, requests), make(chan struct{})
	server := newFakeServer(t, func(command string) string {
		if command == slowLogCommand {
			requested <- struct{}{}
			<-answer
		}
		return "redis_version:7.4.0\nuptime_in_seconds:10\n"
	})
	c := newFakeServerCollector(t, server, time.Second, 30*time.Second)

	status := make(chan int, requests)
	for range requests {
		go func() { status <- topQueries(t.Context(), c).Status }()
	}
	for range requests {
		<-requested
	}

	metrics := collectMetrics(t, c)
	close(answer)

	assert.EqualValues(t, 10, metrics["uptime_in_seconds"])
	for range requests {
		assert.Equal(t, 200, <-status)
	}
	assert.Eventually(t, func() bool { return server.connections.Load() == 1 }, 5*time.Second, 10*time.Millisecond,
		"only the connection of collection stays open")
}

func TestCollector_GarnetSlowKeyspaceIsRequestedOnce(t *testing.T) {
	mock := newMockGarnet(t)
	server := newFakeServer(t, func(command string) string {
		switch command {
		case "info keyspace":
			<-t.Context().Done()
			return ""
		case "info commandstats":
			return mock.info["commandstats"]
		default:
			return mock.info["all"]
		}
	})
	c := newFakeServerCollector(t, server, 200*time.Millisecond, 0)

	metrics := collectMetrics(t, c)

	assert.Equal(t, 1, server.count("info keyspace"), "each request starts another scan of the store")
	assert.Contains(t, metrics, "uptime_in_seconds")
	assert.Contains(t, metrics, `command_calls{command="INFO"}`, "the next commands must work")
	assert.NotContains(t, metrics, `database_keys{db="db0"}`)
}

func newFakeServerCollector(t *testing.T, server *fakeServer, jobTimeout, functionTimeout time.Duration) *Collector {
	t.Helper()
	c := New()
	c.Address = server.address
	c.Timeout = confopt.Duration(jobTimeout)
	c.Functions.TopQueries.Timeout = confopt.Duration(functionTimeout)
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	return c
}

func topQueries(ctx context.Context, c *Collector) *funcapi.FunctionResponse {
	method := redisfunc.Methods()[0]
	return c.funcRouter.Handle(ctx, method.ID, funcapi.ResolveParams(method.RequiredParams, nil))
}
