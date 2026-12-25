// SPDX-License-Identifier: GPL-3.0-or-later

package functions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCutFunctionCallLeavesOtherCallsAloneWhileItStops(t *testing.T) {
	// The SQL Server driver can wait this long for the server to confirm a cancel.
	const stopTime = 10 * time.Second

	for mode, handler := range map[string]string{"shared": "alpha", "agent": "module"} {
		for cause, cut := range map[string]func(context.Context) (context.Context, context.CancelFunc){
			"cancel": context.WithCancel,
			"deadline": func(ctx context.Context) (context.Context, context.CancelFunc) {
				return context.WithTimeout(ctx, time.Second)
			},
		} {
			t.Run(mode+"/"+cause, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h := newCutCallHarness(t, mode)
					var returned atomic.Bool
					ctx, cancel := cut(t.Context())
					defer cancel()
					h.start(t, ctx, handler, func(ctx context.Context) {
						<-ctx.Done()
						time.Sleep(stopTime)
						returned.Store(true)
					})
					if cause == "cancel" {
						cancel()
					}
					<-ctx.Done()
					synctest.Wait()

					h.requireAnswers(t, handler)
					time.Sleep(stopTime - time.Second)
					h.requireAnswers(t, handler)
					require.False(t, returned.Load())

					time.Sleep(time.Second)
					synctest.Wait()
					require.True(t, returned.Load())
					h.requireAnswers(t, handler)
				})
			})
		}
	}
}

func TestStuckFunctionCallBlocksOnlyItsHandler(t *testing.T) {
	for mode, handler := range map[string]string{"shared": "alpha", "agent": "module"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newCutCallHarness(t, mode)
				release := make(chan struct{})
				healthy := make(chan struct{})
				defer close(healthy)
				h.start(t, t.Context(), handler, func(context.Context) { <-healthy })
				for range 2 {
					ctx, cancel := context.WithCancel(t.Context())
					h.start(t, ctx, handler, func(context.Context) { <-release })
					cancel()
					synctest.Wait()
				}

				time.Sleep(functionStopGrace - time.Second)
				h.requireAnswers(t, handler)

				time.Sleep(time.Second)
				synctest.Wait()
				assert.Contains(
					t,
					h.answer(t, 503, h.selection(handler)).ErrorMessage,
					"an earlier call did not stop",
				)
				assert.Contains(t, h.answer(t, 503, nil).ErrorMessage, "an earlier call did not stop",
					"a request without a job must not get the data of another job")
				h.requireOtherJobsAnswer(t, handler)

				release <- struct{}{}
				synctest.Wait()
				h.answer(t, 503, h.selection(handler))

				release <- struct{}{}
				synctest.Wait()
				h.requireAnswers(t, handler)
			})
		})
	}
}

func TestCrashedFunctionHandlerStaysListedAndClosed(t *testing.T) {
	for mode, handler := range map[string]string{"shared": "alpha", "agent": "module"} {
		t.Run(mode, func(t *testing.T) {
			h := newCutCallHarness(t, mode)
			h.handlers[handler].runs <- func(context.Context) { panic("sensitive") }
			for range 2 {
				message := h.answer(t, 503, h.selection(handler)).ErrorMessage
				assert.Contains(t, message, "a request crashed")
				assert.NotContains(t, message, "sensitive")
			}
			assert.Contains(t, h.answer(t, 503, nil).ErrorMessage, "a request crashed",
				"a request without a job must not get the data of another job")
			h.requireOtherJobsAnswer(t, handler)
			h.requirePanicLogged(t, handler, "panic with a value of type string")
		})
	}
}

type panickingRuntimeError struct{}

func (panickingRuntimeError) RuntimeError() {}
func (panickingRuntimeError) Error() string { panic("sensitive") }

func TestFunctionHandlerPanicIsLogged(t *testing.T) {
	for name, test := range map[string]struct {
		run    func()
		reason string
	}{
		"runtime error": {
			run: func() {
				var row *cutCallHandler
				_ = row.name
			},
			reason: "runtime error: invalid memory address or nil pointer dereference",
		},
		"runtime error panics while formatting": {
			run:    func() { panic(panickingRuntimeError{}) },
			reason: "panic with a value of type functions.panickingRuntimeError",
		},
		"text": {
			run:    func() { panic("sensitive") },
			reason: "panic with a value of type string",
		},
		"error": {
			run:    func() { panic(errors.New("sensitive")) },
			reason: "panic with a value of type *errors.errorString",
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newCutCallHarness(t, "shared")
				ctx, cancel := context.WithCancel(t.Context())
				h.start(t, ctx, "alpha", func(ctx context.Context) {
					<-ctx.Done()
					test.run()
				})
				cancel()
				synctest.Wait()
				assert.Contains(t, h.answer(t, 503, h.selection("alpha")).ErrorMessage, "a request crashed")
				h.requirePanicLogged(t, "alpha", test.reason)
			})
		})
	}
}

// cutCallHandler answers with its name. A queued run replaces the work of one call.
type cutCallHandler struct {
	controllerTestHandler
	name string
	runs chan func(context.Context)
}

func (h *cutCallHandler) Handle(ctx context.Context, _ string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	select {
	case run := <-h.runs:
		run(ctx)
	default:
	}
	return &funcapi.FunctionResponse{
		Status: 200,
		Help:   h.name,
	}
}

type cutCallHarness struct {
	*functionInfoHarness
	handlers map[string]*cutCallHandler
	jobs     []string
}

func newCutCallHarness(t *testing.T, mode string) *cutCallHarness {
	t.Helper()
	h := &cutCallHarness{
		handlers: make(map[string]*cutCallHandler),
	}
	h.functionInfoHarness = newFunctionInfoHarness(t, funcapi.FunctionConfig{
		ID: "method",
	}, mode,
		func(job collectorapi.RuntimeJob) funcapi.MethodHandler {
			name := "module"
			if job != nil {
				name = job.Name()
				h.jobs = append(h.jobs, name)
			}
			h.handlers[name] = &cutCallHandler{
				name: name,
				runs: make(chan func(context.Context), 1),
			}
			return h.handlers[name]
		})
	t.Cleanup(func() {
		for _, handle := range h.handles {
			require.NoError(t, handle.CloseAndDrain(context.Background()))
		}
	})
	return h
}

// start begins one call of the handler that does run, and waits until it runs.
func (h *cutCallHarness) start(t *testing.T, ctx context.Context, handler string, run func(context.Context)) {
	t.Helper()
	h.handlers[handler].runs <- run
	decision, err := h.catalog.ResolveAndAcquire(jobmgr.FunctionLookup{
		UID:         "cut",
		Route:       h.route,
		Payload:     h.selection(handler),
		HasPayload:  true,
		ContentType: "application/json",
	})
	require.NoError(t, err)
	require.True(t, decision.Lease.Valid())
	go func() { _, _ = decision.Plan.Work(ctx) }()
	synctest.Wait()
	require.Empty(t, h.handlers[handler].runs, "the call did not reach its handler")
	t.Cleanup(func() { releaseDetachInvocation(t, h.catalog, decision.Lease) })
}

// selection is a request that names the job of the handler, if it has one.
func (h *cutCallHarness) selection(handler string) []byte {
	if len(h.jobs) == 0 {
		return []byte(`{}`)
	}
	return fmt.Appendf(nil, `{"selections":{%q:[%q]}}`, functionJobParameter, handler)
}

type cutCallAnswer struct {
	Help           string
	ErrorMessage   string
	RequiredParams []struct {
		ID      string
		Options []struct{ ID string }
	} `json:"required_params"`
}

func (h *cutCallHarness) answer(t *testing.T, status int, selection []byte, args ...string) cutCallAnswer {
	t.Helper()
	var answer cutCallAnswer
	require.NoError(t, json.Unmarshal(h.call(t, args, selection, status), &answer))
	return answer
}

// requirePanicLogged requires one error that names the handler, the Function, the reason and the place of the panic, but
// not the panic value.
func (h *cutCallHarness) requirePanicLogged(t *testing.T, handler, reason string) {
	t.Helper()
	require.Len(t, h.diagnostics.events, 1)
	event := h.diagnostics.events[0]
	assert.Equal(t, DiagnosticHandlerPanicked, event.Name)
	assert.Equal(t, jobmgr.DiagnosticError, event.Level)
	assert.EqualValues(t, 1, event.Generation)
	assert.Contains(t, event.Resource, handler)
	require.Error(t, event.Err)
	place := `, in functions\.\S+ \(cut_call_test\.go:\d+\) < .*invokeResolved`
	assert.Regexp(t, `^Function "method": `+regexp.QuoteMeta(reason)+place, event.Err.Error())
	assert.NotContains(t, event.Err.Error(), "sensitive")
}

// requireAnswers checks that the handler serves requests that name its job and requests that name none, and that every
// job stays selectable.
func (h *cutCallHarness) requireAnswers(t *testing.T, handler string) {
	t.Helper()
	require.Equal(t, handler, h.answer(t, 200, h.selection(handler)).Help)
	require.Equal(t, handler, h.answer(t, 200, nil).Help, "a request without a job must keep its default")
	h.requireJobsListed(t)
}

func (h *cutCallHarness) requireJobsListed(t *testing.T) {
	t.Helper()
	var listed []string
	for _, param := range h.answer(t, 200, nil, "info").RequiredParams {
		require.Equal(t, functionJobParameter, param.ID)
		for _, option := range param.Options {
			listed = append(listed, option.ID)
		}
	}
	assert.Equal(t, h.jobs, listed)
}

func (h *cutCallHarness) requireOtherJobsAnswer(t *testing.T, blocked string) {
	t.Helper()
	for _, job := range h.jobs {
		if job != blocked {
			assert.Equal(t, job, h.answer(t, 200, h.selection(job)).Help)
		}
	}
	if len(h.jobs) != 0 {
		h.requireJobsListed(t)
	}
}
