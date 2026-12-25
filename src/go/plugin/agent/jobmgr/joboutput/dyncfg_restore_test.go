// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"context"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/stretchr/testify/require"
)

func TestRestoreDisposeReleasesNoWork(t *testing.T) {
	controller, graph, _, output, state := newDynCfgJobTestHarness(t)
	controller.templates = restoreTemplates(
		DynCfgJobControllerConfig{Restore: true, Generation: 9, Modules: controller.modules},
	)
	commands := &activationTestCommands{queue: make(chan activationTestSubmission, 1), stop: make(chan struct{})}
	require.NoError(t, controller.BindBackgroundWorkers(commands, 9, func(err error) {
		t.Errorf("background worker failed: %v", err)
	}))
	t.Cleanup(func() {
		close(commands.stop)
		controller.scheduler.StopBackgroundWorkers()
		require.NoError(t, controller.scheduler.WaitBackgroundWorkers(context.Background()))
	})
	scope := lifecycle.ResourceTransactionScope{ID: "module_job"}
	request := DynCfgJobRequest{
		Args: []string{
			"go.d:collector:module",
			"restore",
			controller.templates["module"],
			"1",
			"enabled",
			"saved",
			"job",
		},
		Payload:    []byte(`{"option_str":"saved"}`),
		HasPayload: true,
	}
	prepared, err := controller.Prepare(t.Context(), request, nil, scope, lifecycle.LongLivedPermit{})
	require.NoError(t, err)
	require.Equal(t, 1, state.collectorCleanup, "only the structural validation module was used")
	_, exists := graph.Lookup(scope.ID)
	require.False(t, exists)
	require.Nil(t, controller.candidates.view(scope.ID))
	_, started := controller.scheduler.accepted.currentToken(scope.ID)
	require.False(t, started)
	_, err = prepared.Dispose(t.Context())
	require.NoError(t, err)
	require.Empty(t, output.String())
	require.Nil(t, controller.candidates.view(scope.ID))
	_, started = controller.scheduler.accepted.currentToken(scope.ID)
	require.False(t, started)
}

func TestRestoreCommandIdentity(t *testing.T) {
	controller, _, _, _, _ := newDynCfgJobTestHarness(t)
	const template = "go.d:collector:module"
	const job = template + ":name"
	_, failure := controller.resolveRequest(
		DynCfgJobRequest{Args: []string{job, "restore", "g1", "1", "enabled", "file"}},
	)
	require.True(t, failure.valid, "legacy route cannot opt in with a command")
	controller.templates = map[string]string{"module": "g1"}
	for name, args := range map[string][]string{
		"empty child":        {template, "restore", "g1", "1", "enabled", "saved", ""},
		"empty suffix":       {template + ":", "restore", "g1", "1", "enabled", "saved"},
		"missing child":      {template, "restore", "g1", "1", "enabled", "saved"},
		"nested child":       {job, "restore", "g1", "1", "enabled", "saved", "other"},
		"file via template":  {template, "restore", "g1", "1", "enabled", "file", "name"},
		"unknown policy":     {job, "restore", "g1", "1", "unknown", "file"},
		"invalid generation": {job, "restore", "bad name", "1", "enabled", "file"},
		"zero revision":      {job, "restore", "g1", "0", "enabled", "file"},
		"overflow revision":  {job, "restore", "g1", "18446744073709551616", "enabled", "file"},
		"extra word":         {job, "enable", "other", "restore-v1", "g1", "1"},
		"missing add name":   {template, "add", "restore-v1", "g1", "1"},
	} {
		t.Run(name, func(t *testing.T) {
			_, failure := controller.resolveRequest(DynCfgJobRequest{Args: args})
			require.True(t, failure.valid)
		})
	}
	creator := controller.modules["module"]
	creator.InstancePolicy = collectorapi.InstancePolicySingle
	controller.modules["module"] = creator
	_, failure = controller.resolveRequest(
		DynCfgJobRequest{Args: []string{template, "restore", "g1", "1", "enabled", "saved", "module"}},
	)
	require.True(t, failure.valid)
}
