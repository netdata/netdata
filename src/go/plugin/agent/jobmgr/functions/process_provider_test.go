// SPDX-License-Identifier: GPL-3.0-or-later
package functions

import (
	"context"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/stretchr/testify/require"
)

func TestProcessProvidersFollowModulePublication(t *testing.T) {
	provider := func(id, module string) funcapi.ProcessFunctionProvider {
		return funcapi.ProcessFunctionProvider{
			ID:               id,
			RunningJobModule: module,
			Functions:        func() []funcapi.FunctionConfig { return []funcapi.FunctionConfig{{ID: "read"}} },
			NewHandler:       func() funcapi.MethodHandler { return &controllerTestHandler{} },
		}
	}
	modules := collectorapi.Registry{"group": {}, "other": {}}
	controller, catalog, err := newControllerTestWithProviders(t, 1, modules, []funcapi.ProcessFunctionProvider{
		provider("always", ""),
		provider("group", "group"), // provider and collector can share a name
		provider("control", "group"),
		provider("omitted", "disabled"),
	})
	require.NoError(t, err)
	port := newRecordingPublicationPort()
	publication, err := NewPublication(1, port)
	require.NoError(t, err)
	require.NoError(t, controller.Bind(&controllerTestMutationPort{catalog: catalog}, publication))
	require.NoError(t, controller.Activate())
	stage := func(module, name string) *JobHandle {
		t.Helper()
		job := &controllerTestJob{
			fullName: module + "_" + name,
			module:   module,
			name:     name,
			running:  true,
		}
		handle, err := prepareControllerTestJob(t, controller, lifecycle.ResourceIdentity{
			ID:         job.FullName(),
			Generation: 1,
		}, job)
		require.NoError(t, err)
		return handle
	}
	ctx := t.Context()
	other := stage("other", "first")
	require.NoError(t, other.Publish())
	first := stage("group", "first")
	require.NoError(t, controller.ReconcileProcessProviders(ctx))
	require.Equal(t, []string{"publish:always:read"}, port.eventsSnapshot())

	require.NoError(t, first.Publish())
	second := stage("group", "second")
	require.NoError(t, second.Publish())
	require.NoError(t, first.CloseAndDrain(ctx))
	require.EqualValues(t, 2, publication.version, "both providers publish in one transition")
	require.Equal(t, []string{"publish:always:read", "publish:control:read", "publish:group:read"}, port.eventsSnapshot())

	// A request admitted before withdrawal retains its generation. New requests are rejected.
	admitted, err := catalog.ResolveAndAcquire(jobmgr.FunctionLookup{UID: "before", Route: "control:read"})
	require.NoError(t, err)
	require.Zero(t, admitted.Rejected)
	require.NoError(t, second.CloseAndDrain(ctx))
	require.EqualValues(t, 3, publication.version)
	require.Equal(t, []string{"withdraw:control:read", "withdraw:group:read"}, port.eventsSnapshot()[3:])
	after, err := catalog.ResolveAndAcquire(jobmgr.FunctionLookup{UID: "after", Route: "control:read"})
	require.NoError(t, err)
	require.NotZero(t, after.Rejected)

	third := stage("group", "third")
	require.NoError(t, third.Publish())
	require.EqualValues(t, 4, publication.version)
	_, err = admitted.Plan.Work(ctx)
	require.NoError(t, err)
	cleanup, err := catalog.ReleaseInvocation(admitted.Lease)
	require.NoError(t, err)
	require.True(t, cleanup.Valid())
	_, err = cleanup.Work()(ctx)
	require.NoError(t, err)
	require.NoError(t, catalog.CompleteCleanup(cleanup.Ref()))
	require.NoError(t, third.CloseAndDrain(ctx))
	require.NoError(t, other.CloseAndDrain(ctx))
}

func newProcessReadinessController(t *testing.T, available func() bool) (*Controller, *Catalog, *recordingPublicationPort) {
	t.Helper()
	provider := funcapi.ProcessFunctionProvider{
		ID:               "history",
		RunningJobModule: "module",
		Functions: func() []funcapi.FunctionConfig {
			return []funcapi.FunctionConfig{{ID: "read", Available: available}}
		},
		NewHandler: func() funcapi.MethodHandler { return &controllerTestHandler{} },
	}
	controller, catalog, err := newControllerTestWithProviders(t, 1,
		collectorapi.Registry{"module": {}}, []funcapi.ProcessFunctionProvider{provider})
	require.NoError(t, err)
	port := newRecordingPublicationPort()
	publication, err := NewPublication(1, port)
	require.NoError(t, err)
	require.NoError(t, controller.Bind(&controllerTestMutationPort{catalog: catalog}, publication))
	require.NoError(t, controller.Activate())
	return controller, catalog, port
}

func TestProcessProviderRejectsExitedJobBeforeDetach(t *testing.T) {
	controller, catalog, port := newProcessReadinessController(t, nil)
	_, first := prepareReadinessJob(t, controller, "first")
	require.NoError(t, first.Publish())
	h := &functionInfoHarness{catalog: catalog, route: "history:read"}
	h.call(t, nil, nil, 200)
	// ManagedRun clears IsRunning before the queued failure transaction detaches the job.
	first.bundle.job.(*controllerTestJob).running = false
	h.call(t, nil, nil, 404)
	h.call(t, []string{"info"}, nil, 404)
	_, second := prepareReadinessJob(t, controller, "second")
	require.NoError(t, second.Publish())
	h.call(t, nil, nil, 200)
	require.NoError(t, second.CloseAndDrain(t.Context()))
	require.Equal(t, []string{"publish:history:read", "withdraw:history:read"}, port.eventsSnapshot())
}

func TestProcessProviderPollCannotPublishAfterLastExit(t *testing.T) {
	for name, detach := range map[string]bool{"detached": true, "awaiting detach": false} {
		t.Run(name, func(t *testing.T) {
			// Start unavailable, then hold a positive observation until the last job leaves.
			observations := make(chan bool, 1)
			observations <- false
			controller, _, port := newProcessReadinessController(t, func() bool {
				select {
				case ready := <-observations:
					return ready
				case <-t.Context().Done():
					return false
				}
			})
			_, first := prepareReadinessJob(t, controller, "first")
			require.NoError(t, first.Publish())
			require.NoError(t, controller.ReconcileProcessProviders(t.Context()))
			if detach {
				require.NoError(t, first.CloseAndDrain(t.Context()))
			} else {
				first.bundle.job.(*controllerTestJob).running = false
			}
			observations <- true
			require.Eventually(t, func() bool {
				controller.mu.Lock()
				defer controller.mu.Unlock()
				state := controller.availability[functionOwner{name: "history", process: true}]
				return state != nil && !state.active
			}, time.Second, time.Millisecond)
			require.Empty(t, port.eventsSnapshot())

			_, next := prepareReadinessJob(t, controller, "next")
			require.NoError(t, next.Publish())
			require.Equal(t, []string{"publish:history:read"}, port.eventsSnapshot())
		})
	}
}

func TestContextProviderWithoutProductionComposition(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(map[bool]string{true: "no declarations", false: "declared"}[empty], func(t *testing.T) {
			calls := 0
			handler := &controllerTestHandler{}
			provider := funcapi.ProcessFunctionProvider{
				ID: "history",
				Functions: func() []funcapi.FunctionConfig {
					if empty {
						return nil
					}
					return []funcapi.FunctionConfig{{ID: "read"}}
				},
				NewHandlerWithContext: func(ctx funcapi.ProcessFunctionContext) funcapi.MethodHandler {
					calls++
					require.Nil(t, ctx.LookupVnodeGUID)
					return handler
				},
			}
			require.NoError(t, ValidateProcessProviders([]funcapi.ProcessFunctionProvider{provider}))
			plan, err := buildProcessProviderPlan(provider)
			require.NoError(t, err)
			plan.agentBundle.retire()
			require.NoError(t, plan.agentBundle.wait(context.Background()))
			if empty {
				require.Zero(t, calls)
				require.Zero(t, handler.cleanups)
			} else {
				require.Equal(t, 1, calls)
				require.Equal(t, 1, handler.cleanups)
			}
		})
	}
}

func TestContextProviderFactoryPanicIsContained(t *testing.T) {
	_, err := buildProcessProviderPlan(funcapi.ProcessFunctionProvider{
		ID:                    "history",
		Functions:             func() []funcapi.FunctionConfig { return []funcapi.FunctionConfig{{ID: "read"}} },
		NewHandlerWithContext: func(funcapi.ProcessFunctionContext) funcapi.MethodHandler { panic("fixture") },
	})
	require.ErrorContains(t, err, "panic")
}
