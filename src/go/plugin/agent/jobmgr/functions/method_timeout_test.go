// SPDX-License-Identifier: GPL-3.0-or-later

package functions

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMethodTimeoutBoundsStructuredRequests(t *testing.T) {
	// The harness request context has no deadline, so a deadline a handler sees comes from MethodTimeout.
	for name, test := range map[string]struct {
		timeout    time.Duration // negative: the handler does not implement MethodTimeoutHandler
		wantBudget time.Duration // 0: no deadline
	}{
		"handler without the extension": {timeout: -1},
		"zero timeout":                  {timeout: 0},
		"method timeout":                {timeout: 2 * time.Second, wantBudget: 2 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			var calls deadlineRecorder
			h := newFunctionInfoHarness(t, funcapi.FunctionConfig{ID: "events"}, "shared",
				func(collectorapi.RuntimeJob) funcapi.MethodHandler {
					handler := &structuredInfoHandler{
						t: t,
						params: func(ctx context.Context, _ string) ([]funcapi.ParamConfig, error) {
							calls.record("params", ctx)
							return nil, nil
						},
						handle: func(ctx context.Context, _ string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
							calls.record("handle", ctx)
							return &funcapi.FunctionResponse{Status: 200}
						},
					}
					if test.timeout < 0 {
						return handler
					}
					return &methodTimeoutHandler{MethodHandler: handler, timeout: test.timeout}
				})

			h.call(t, []string{"info", "__job:alpha"}, nil, 200)
			info := calls.take()
			require.Equal(t, []string{"params"}, info.names, "scoped info")
			info.assertBudget(t, test.wantBudget)

			h.call(t, []string{"__job:alpha"}, nil, 200)
			data := calls.take()
			require.Equal(t, []string{"params", "handle"}, data.names, "data request")
			data.assertBudget(t, test.wantBudget)
			assert.Equal(t, data.deadlines[0], data.deadlines[1], "MethodParams and Handle share one deadline")
		})
	}
}

func TestMethodTimeoutPassedDuringParameterDiscovery(t *testing.T) {
	for name, test := range map[string]struct {
		paramsErr   error
		wantMessage string
	}{
		"discovery returns nil": {
			wantMessage: "timed out while providing parameters",
		},
		"discovery returns an error": {
			paramsErr:   errors.New("the source did not answer; raise the events timeout"),
			wantMessage: "timed out while providing parameters: the source did not answer; raise the events timeout",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var handled atomic.Bool
			h := newFunctionInfoHarness(t, funcapi.FunctionConfig{ID: "events"}, "shared",
				func(collectorapi.RuntimeJob) funcapi.MethodHandler {
					return &methodTimeoutHandler{
						MethodHandler: &structuredInfoHandler{
							t: t,
							params: func(ctx context.Context, _ string) ([]funcapi.ParamConfig, error) {
								<-ctx.Done() // the source does not answer within the method's timeout
								return nil, test.paramsErr
							},
							handle: func(context.Context, string, funcapi.ResolvedParams) *funcapi.FunctionResponse {
								handled.Store(true)
								return &funcapi.FunctionResponse{Status: 200}
							},
						},
						timeout: 10 * time.Millisecond,
					}
				})

			// Neither the declared parameters nor validation against them may hide the timeout.
			for _, args := range [][]string{{"info", "__job:alpha"}, {"__job:alpha"}} {
				payload := h.call(t, args, nil, 504)
				var response struct {
					ErrorMessage string `json:"errorMessage"`
				}
				require.NoError(t, json.Unmarshal(payload, &response))
				assert.Contains(t, response.ErrorMessage, test.wantMessage, args)
			}
			assert.False(t, handled.Load(), "Handle does not run after the method's timeout passed")
		})
	}
}

func TestMethodTimeoutBoundsRawRequests(t *testing.T) {
	var calls deadlineRecorder
	h := newFunctionInfoHarness(t, managedInfoTestMethod(), "shared", func(collectorapi.RuntimeJob) funcapi.MethodHandler {
		return &methodTimeoutHandler{
			MethodHandler: &managedInfoHandler{
				t: t,
				handle: func(ctx context.Context, _ funcapi.RawMethodRequest) *funcapi.FunctionResponse {
					calls.record("raw", ctx)
					return &funcapi.FunctionResponse{Status: 200}
				},
			},
			timeout: 2 * time.Second,
		}
	})

	h.call(t, []string{"__job:alpha"}, nil, 200)
	got := calls.take()
	require.Equal(t, []string{"raw"}, got.names)
	got.assertBudget(t, 2*time.Second)
}

// methodTimeoutHandler adds MethodTimeoutHandler to a test handler, forwarding HandleRaw when it has one.
type methodTimeoutHandler struct {
	funcapi.MethodHandler
	timeout time.Duration
}

func (h *methodTimeoutHandler) MethodTimeout(string) time.Duration { return h.timeout }

func (h *methodTimeoutHandler) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	return h.MethodHandler.(funcapi.RawMethodHandler).HandleRaw(ctx, req)
}

// deadlineRecorder records which handler calls ran and the deadline and remaining time each saw.
type deadlineRecorder struct {
	mu sync.Mutex
	deadlineCalls
}

type deadlineCalls struct {
	names     []string
	deadlines []time.Time
	remaining []time.Duration
}

func (r *deadlineRecorder) record(name string, ctx context.Context) {
	deadline, ok := ctx.Deadline()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.names = append(r.names, name)
	r.deadlines = append(r.deadlines, deadline)
	remaining := time.Duration(-1)
	if ok {
		remaining = time.Until(deadline)
	}
	r.remaining = append(r.remaining, remaining)
}

func (r *deadlineRecorder) take() deadlineCalls {
	r.mu.Lock()
	defer r.mu.Unlock()
	calls := r.deadlineCalls
	r.deadlineCalls = deadlineCalls{}
	return calls
}

// assertBudget checks that every call saw a deadline at most budget away, or no deadline when budget is 0.
func (c deadlineCalls) assertBudget(t *testing.T, budget time.Duration) {
	t.Helper()
	for i, remaining := range c.remaining {
		if budget == 0 {
			assert.Equal(t, time.Duration(-1), remaining, "%s: no deadline", c.names[i])
			continue
		}
		assert.Greater(t, remaining, budget/2, c.names[i])
		assert.LessOrEqual(t, remaining, budget, c.names[i])
	}
}
