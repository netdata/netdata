// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/redis/redisfunc"
)

const slowLogCommand = "slowlog get -1"

func TestCollector_TopQueriesTimeout(t *testing.T) {
	const never = time.Minute
	const handshake = "hello"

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
			resp := topQueries(t, c)

			assert.Equal(t, test.wantStatus, resp.Status, resp.Message)
			assert.Less(t, time.Since(startedAt), 5*time.Second)
			assert.Equal(t, test.wantRequests, server.count(slowLogCommand), "requests")
		})
	}
}

func TestCollector_CollectDuringTopQueries(t *testing.T) {
	requested, answer := make(chan struct{}), make(chan struct{})
	noteRequest := sync.OnceFunc(func() { close(requested) })
	server := newFakeServer(t, func(command string) string {
		if command == slowLogCommand {
			noteRequest()
			<-answer
		}
		return "redis_version:7.4.0\nuptime_in_seconds:10\n"
	})
	c := newFakeServerCollector(t, server, time.Second, 30*time.Second)

	status := make(chan int)
	go func() { status <- topQueries(t, c).Status }()
	<-requested

	metrics := collectMetrics(t, c)
	close(answer)

	assert.EqualValues(t, 10, metrics["uptime_in_seconds"])
	assert.Equal(t, 200, <-status)
	pool, ok := c.rdb.(interface{ PoolStats() *redis.PoolStats })
	require.True(t, ok)
	assert.EqualValues(t, 1, pool.PoolStats().TotalConns, "connections kept open")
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

func topQueries(t *testing.T, c *Collector) *funcapi.FunctionResponse {
	method := redisfunc.Methods()[0]
	return c.funcRouter.Handle(t.Context(), method.ID, funcapi.ResolveParams(method.RequiredParams, nil))
}
