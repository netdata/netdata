// SPDX-License-Identifier: GPL-3.0-or-later

package functions

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/containment"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFunctionBundleRejectsTypedNilMethodHandler(t *testing.T) {
	var handler *typedNilBundleTestHandler
	bundle, err := newAgentFunctionBundle(
		"module",
		collectorapi.Creator{
			MethodHandler: func(collectorapi.RuntimeJob) funcapi.MethodHandler {
				return handler
			},
		},
		[]funcapi.FunctionConfig{{ID: "method"}},
	)
	if bundle != nil {
		bundle.retire()
		require.NoError(t, bundle.wait(context.Background()))
	}
	require.Nil(t, bundle)
	require.ErrorContains(t, err, "nil method handler")
}

func TestFunctionBundleMarksFailedConstructionRollbackRetained(t *testing.T) {
	bundle, err := newAgentFunctionBundle(
		"module",
		collectorapi.Creator{
			MethodHandler: func(collectorapi.RuntimeJob) funcapi.MethodHandler {
				return &failedRollbackBundleTestHandler{}
			},
		},
		[]funcapi.FunctionConfig{{
			ID: "method",
			Available: func() bool {
				panic("availability failed")
			},
		}},
	)
	require.Nil(t, bundle)
	require.Error(t, err)
	require.ErrorIs(t, err, lifecycle.ErrTaskPanic)
	require.True(t, lifecycle.OwnershipRetained(err))
}

func TestFunctionBundleDoesNotStartInvocationAfterCallerCancellation(t *testing.T) {
	attempts, err := containment.NewAuthority(nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		attempts.BeginShutdown()
		require.NoError(t, attempts.Shutdown(context.Background()))
	})
	bundle, err := newAgentFunctionBundle(
		"module",
		collectorapi.Creator{
			MethodHandler: func(collectorapi.RuntimeJob) funcapi.MethodHandler {
				return &controllerTestHandler{}
			},
		},
		nil,
	)
	require.NoError(t, err)
	require.NoError(t, bundle.bindContainment(attempts, nil, 1, "bundle", "module"))
	t.Cleanup(func() {
		bundle.retire()
		require.NoError(t, bundle.wait(context.Background()))
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var calls atomic.Int32

	_, err = bundle.invoke(ctx, "method", func(context.Context) (lifecycle.SealedResult, error) {
		calls.Add(1)
		return lifecycle.NewSealedResult(200, "application/json", nil)
	})

	require.NoError(t, err)
	bundle.mu.Lock()
	invocationID := bundle.invocationID
	bundle.mu.Unlock()
	require.Zero(t, invocationID)
	require.Zero(t, calls.Load())
	require.Equal(t, containment.Census{}, attempts.Census())
}

func TestFunctionBundlePanicPermanentlyClosesBundleWithoutInvocationTombstones(t *testing.T) {
	attempts, err := containment.NewAuthority(nil)
	require.NoError(t, err)
	bundle, err := newAgentFunctionBundle(
		"module",
		collectorapi.Creator{
			MethodHandler: func(collectorapi.RuntimeJob) funcapi.MethodHandler {
				return &controllerTestHandler{}
			},
		},
		nil,
	)
	require.NoError(t, err)
	require.NoError(t, bundle.bindContainment(attempts, nil, 1, "1/module/agent", "module"))

	calls := 0
	for range 3 {
		_, err = bundle.invoke(context.Background(), "method", func(context.Context) (lifecycle.SealedResult, error) {
			calls++
			panic("handler failed")
		})
		require.NoError(t, err)
	}
	require.EqualValues(t, 1, calls)
	require.Zero(t, attempts.Census().Quarantined)

	bundle.retire()
	require.NoError(t, bundle.wait(context.Background()))
	require.NoError(t, attempts.Shutdown(context.Background()))
}

type typedNilBundleTestHandler struct{}

func (*typedNilBundleTestHandler) MethodParams(
	context.Context,
	string,
) ([]funcapi.ParamConfig, error) {
	return nil, nil
}

func (*typedNilBundleTestHandler) Handle(
	context.Context,
	string,
	funcapi.ResolvedParams,
) *funcapi.FunctionResponse {
	return &funcapi.FunctionResponse{Status: 200}
}

func (*typedNilBundleTestHandler) Cleanup(context.Context) {}

type failedRollbackBundleTestHandler struct {
	typedNilBundleTestHandler
}

func (*failedRollbackBundleTestHandler) Cleanup(context.Context) {
	panic(errors.New("cleanup failed"))
}

func TestStuckFunctionInvocationRejectsAvailabilityPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var polls atomic.Int32
		bundle := newPolledFunctionBundle(t, func() bool {
			polls.Add(1)
			return true
		})
		initial := polls.Load()
		release := make(chan struct{})
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			_, _ = bundle.invoke(ctx, "method", func(context.Context) (lifecycle.SealedResult, error) {
				<-release
				return lifecycle.NewSealedResult(200, "application/json", nil)
			})
		}()
		synctest.Wait()
		cancel()
		time.Sleep(functionStopGrace)
		synctest.Wait()

		poll, err := bundle.startAvailabilityPoll()
		require.ErrorIs(t, err, jobmgr.ErrProcessAttemptBusy)
		require.Nil(t, poll.attempt)
		require.Equal(t, initial, polls.Load())

		close(release)
		synctest.Wait()
		poll, err = bundle.startAvailabilityPoll()
		require.NoError(t, err)
		require.NoError(t, poll.attempt.Await(t.Context()))
		require.Equal(t, initial+1, polls.Load())
	})
}

func TestStuckAvailabilityPollRejectsFunctionInvocations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var blocking atomic.Bool
		release := make(chan struct{})
		bundle := newPolledFunctionBundle(t, func() bool {
			if blocking.Load() {
				<-release
			}
			return true
		})
		calls := 0
		invoke := func() {
			t.Helper()
			_, err := bundle.invoke(t.Context(), "method", func(context.Context) (lifecycle.SealedResult, error) {
				calls++
				return lifecycle.NewSealedResult(200, "application/json", nil)
			})
			require.NoError(t, err)
		}
		blocking.Store(true)
		poll, err := bundle.startAvailabilityPoll()
		require.NoError(t, err)
		synctest.Wait()
		require.True(t, poll.attempt.Cut(jobmgr.ErrProcessAttemptSuperseded))

		time.Sleep(functionStopGrace - time.Second)
		invoke()
		require.Equal(t, 1, calls)

		time.Sleep(time.Second)
		synctest.Wait()
		invoke()
		require.Equal(t, 1, calls)

		close(release)
		synctest.Wait()
		invoke()
		require.Equal(t, 2, calls)
	})
}

func TestFunctionCallbackReportsFirstStuckCallback(t *testing.T) {
	bundle := newPolledFunctionBundle(t, func() bool { return true })
	callbacks := make([]*functionCallback, 3)
	for i := range callbacks {
		callbacks[i] = &functionCallback{bundle: bundle}
		bundle.references++
	}
	returned, first, second := callbacks[0], callbacks[1], callbacks[2]

	returned.complete()
	assert.False(t, returned.markStuck(), "a callback that has returned must not block the handler")
	assert.Zero(t, bundle.stuckCallbacks)

	assert.True(t, first.markStuck())
	assert.False(t, second.markStuck())
	assert.Equal(t, 2, bundle.stuckCallbacks)
	first.complete()
	second.complete()
	assert.Zero(t, bundle.stuckCallbacks)
}

func TestCrashedFunctionHandlerRejectsAvailabilityPoll(t *testing.T) {
	bundle := newPolledFunctionBundle(t, func() bool { return true })
	_, err := bundle.invoke(t.Context(), "method", func(context.Context) (lifecycle.SealedResult, error) { panic("sensitive") })
	require.NoError(t, err)

	_, err = bundle.startAvailabilityPoll()
	require.ErrorIs(t, err, jobmgr.ErrProcessAttemptBusy)
}

func newPolledFunctionBundle(t *testing.T, available func() bool) *functionBundle {
	t.Helper()
	attempts, err := containment.NewAuthority(nil)
	require.NoError(t, err)
	bundle, err := newAgentFunctionBundle(
		"module",
		collectorapi.Creator{
			MethodHandler: func(collectorapi.RuntimeJob) funcapi.MethodHandler {
				return &controllerTestHandler{}
			},
		},
		[]funcapi.FunctionConfig{{ID: "method", Available: available}},
	)
	require.NoError(t, err)
	require.NoError(t, bundle.bindContainment(attempts, nil, 1, "1/module/agent", "module"))
	t.Cleanup(func() {
		bundle.retire()
		require.NoError(t, bundle.wait(context.Background()))
	})
	return bundle
}

func TestContainedAvailabilityPollFinisherDoesNotWaitForPhysicalRelease(t *testing.T) {
	attempts, err := containment.NewAuthority(nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		attempts.BeginShutdown()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(t, attempts.Shutdown(ctx))
	})
	var blocking atomic.Bool
	entered := make(chan struct{})
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	creator := collectorapi.Creator{
		MethodHandler: func(collectorapi.RuntimeJob) funcapi.MethodHandler {
			return &controllerTestHandler{}
		},
	}
	bundle, err := newAgentFunctionBundle(
		"module",
		creator,
		[]funcapi.FunctionConfig{{
			ID: "method",
			Available: func() bool {
				if blocking.Load() {
					close(entered)
					<-release
				}
				return true
			},
		}},
	)
	require.NoError(t, err)
	require.NoError(t, bundle.bindContainment(attempts, nil, 1, "1/module/agent", "module"))
	blocking.Store(true)
	poll, err := bundle.startAvailabilityPoll()
	require.NoError(t, err)
	waitBundleContainmentTestValue(t, entered, "availability callback entry")
	finished := make(chan struct{})
	go func() {
		poll.await()
		close(finished)
	}()

	require.True(t, poll.attempt.Cut(jobmgr.ErrProcessAttemptSuperseded))
	waitBundleContainmentTestValue(t, finished, "availability poll finisher")

	close(release)
	released = true
	<-poll.attempt.Released()
	bundle.retire()
	require.NoError(t, bundle.wait(context.Background()))
}

func waitBundleContainmentTestValue[T any](
	t *testing.T,
	result <-chan T,
	name string,
) T {
	t.Helper()
	select {
	case value := <-result:
		return value
	case <-time.After(time.Second):
		require.FailNowf(t, "test failed", "%s did not settle", name)
		var zero T
		return zero
	}
}

func TestFunctionBundleAvailabilityPollIsPerBundleBusy(t *testing.T) {
	attempts, err := containment.NewAuthority(nil)
	require.NoError(t, err)
	var blocking atomic.Bool
	entered := make(chan struct{})
	release := make(chan struct{})
	bundle, err := newAgentFunctionBundle(
		"module",
		collectorapi.Creator{
			MethodHandler: func(collectorapi.RuntimeJob) funcapi.MethodHandler {
				return &controllerTestHandler{}
			},
		},
		[]funcapi.FunctionConfig{{
			ID: "method",
			Available: func() bool {
				if blocking.Load() {
					close(entered)
					<-release
				}
				return true
			},
		}},
	)
	require.NoError(t, err)
	require.NoError(t, bundle.bindContainment(attempts, nil, 1, "1/module/agent", "module"))
	blocking.Store(true)

	poll, err := bundle.startAvailabilityPoll()
	require.NoError(t, err)
	<-entered
	require.True(t, poll.attempt.Cut(jobmgr.ErrProcessAttemptSuperseded))
	require.ErrorIs(t, poll.attempt.Await(context.Background()), jobmgr.ErrProcessAttemptSuperseded)

	_, err = bundle.startAvailabilityPoll()
	require.ErrorIs(t, err, jobmgr.ErrProcessAttemptBusy)
	close(release)
	<-poll.attempt.Released()
	blocking.Store(false)

	poll, err = bundle.startAvailabilityPoll()
	require.NoError(t, err)
	require.NoError(t, poll.attempt.Await(context.Background()))
	require.NoError(t, (<-poll.workerResult).err)
	bundle.retire()
	require.NoError(t, bundle.wait(context.Background()))
}

func TestFunctionBundleCutAvailabilityPollCannotPublishLateResult(t *testing.T) {
	attempts, err := containment.NewAuthority(nil)
	require.NoError(t, err)
	var available atomic.Bool
	var blocking atomic.Bool
	entered := make(chan struct{})
	release := make(chan struct{})
	bundle, err := newAgentFunctionBundle(
		"module",
		collectorapi.Creator{
			MethodHandler: func(collectorapi.RuntimeJob) funcapi.MethodHandler {
				return &controllerTestHandler{}
			},
		},
		[]funcapi.FunctionConfig{{
			ID: "method",
			Available: func() bool {
				if blocking.Load() {
					close(entered)
					<-release
				}
				return available.Load()
			},
		}},
	)
	require.NoError(t, err)
	require.NoError(t, bundle.bindContainment(attempts, nil, 1, "1/module/agent", "module"))
	available.Store(true)
	blocking.Store(true)

	poll, err := bundle.startAvailabilityPoll()
	require.NoError(t, err)
	<-entered
	require.True(t, poll.attempt.Cut(jobmgr.ErrProcessAttemptSuperseded))
	close(release)
	<-poll.attempt.Released()

	require.False(t, bundle.available("method"))
	bundle.retire()
	require.NoError(t, bundle.wait(context.Background()))
}

func TestFunctionBundleAvailabilityPollPreventsConcurrentCleanup(t *testing.T) {
	attempts, err := containment.NewAuthority(nil)
	require.NoError(t, err)
	handler := &controllerTestHandler{}
	var blocking atomic.Bool
	entered := make(chan struct{})
	release := make(chan struct{})
	bundle, err := newAgentFunctionBundle(
		"module",
		collectorapi.Creator{
			MethodHandler: func(collectorapi.RuntimeJob) funcapi.MethodHandler {
				return handler
			},
		},
		[]funcapi.FunctionConfig{{
			ID: "method",
			Available: func() bool {
				if blocking.Load() {
					close(entered)
					<-release
				}
				return true
			},
		}},
	)
	require.NoError(t, err)
	require.NoError(t, bundle.bindContainment(attempts, nil, 1, "1/module/agent", "module"))
	blocking.Store(true)

	poll, err := bundle.startAvailabilityPoll()
	require.NoError(t, err)
	<-entered
	bundle.retire()
	bundle.mu.Lock()
	cleanupStarted := bundle.cleanupStart
	references := bundle.references
	bundle.mu.Unlock()
	require.False(t, cleanupStarted)
	require.Positive(t, references)
	require.Zero(t, handler.cleanupCount())

	close(release)
	<-poll.attempt.Released()
	require.NoError(t, (<-poll.workerResult).err)
	require.Eventually(t, func() bool {
		return handler.cleanupCount() == 1
	}, time.Second, time.Millisecond)
	require.NoError(t, bundle.wait(context.Background()))
}

func TestContainedFunctionControllerPublishesSuccessfulAvailabilityTransition(t *testing.T) {
	attempts, err := containment.NewAuthority(nil)
	require.NoError(t, err)
	var available atomic.Bool
	controller, catalog, err := NewContainedController(
		context.Background(),
		1,
		attempts,
		nil,
		collectorapi.Registry{
			"module": {
				AgentFunctions: func() []funcapi.FunctionConfig {
					return []funcapi.FunctionConfig{{
						ID:        "method",
						Available: available.Load,
					}}
				},
				MethodHandler: func(collectorapi.RuntimeJob) funcapi.MethodHandler {
					return &controllerTestHandler{}
				},
			},
		},
	)
	require.NoError(t, err)
	mutations := controllerTestMutationPort{catalog: catalog}
	publicationPort := &availabilityPublicationPort{
		published: make(chan PublicationRecord, 1),
	}
	publication, err := NewPublication(1, publicationPort)
	require.NoError(t, err)
	require.NoError(t, controller.Bind(&mutations, publication))
	require.NoError(t, controller.Activate())

	available.Store(true)
	require.NoError(t, controller.ReconcileModule(context.Background(), "module"))
	select {
	case record := <-publicationPort.published:
		require.Equal(t, "module:method", record.Name)
	case <-time.After(time.Second):
		require.FailNow(t, "test failed", "availability transition was not published")
	}

	require.NoError(t, controller.BeginShutdown(1))
	require.NoError(t, catalog.BeginClose())
	for {
		cleanups, more, closeErr := catalog.CloseStep(jobmgr.MaximumFunctionCloseQuantum)
		require.NoError(t, closeErr)
		for _, cleanup := range cleanups {
			runCleanupPlan(t, catalog, cleanup)
		}
		if !more {
			break
		}
	}
	require.NoError(t, controller.Stop(context.Background(), 1))
	shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, attempts.Shutdown(shutdownCtx))
}

type availabilityPublicationPort struct {
	published chan PublicationRecord
}

func (app *availabilityPublicationPort) Publish(record PublicationRecord) error {
	app.published <- record
	return nil
}

func (*availabilityPublicationPort) Withdraw(string) error {
	return nil
}
