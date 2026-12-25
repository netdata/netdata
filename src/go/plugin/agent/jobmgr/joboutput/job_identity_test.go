// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/stretchr/testify/require"
)

func TestJobIdentityUnlistedRetryAndStaleWake(t *testing.T) {
	c := newCandidateController(1)
	first := candidateTestConfig("same", "stock").SetSourceType(confgroup.TypeStock)
	other := candidateTestConfig("same", "other").SetModule("test_job").SetName("test_job")
	lane := first.FullName()
	stock := candidateTestInventory(1, false, first)
	candidateInventory(t, c, stock, 0)
	probe := candidateEnable(t, c, 0).Decision.Work
	failed := candidateResult(t, c, probe, candidateOutcome{
		Kind:  candidateFailed,
		Retry: candidateRetryPolicy{cadence: 10},
	}, 0)
	require.NotNil(t, failed.Decision.Wake)
	require.False(t, failed.after.Binding.Listed)
	wake := *failed.Decision.Wake

	arrival := candidateTestInventory(2, false, other)
	arrival.Sources["same"] = 2
	arrival.Candidates[0].Incarnation = 2
	conflict := candidateInventory(t, c, arrival, 1)
	require.Nil(t, conflict.Decision.Work)
	require.Equal(t, wake, *conflict.Decision.Wake)
	require.Equal(t, first, conflict.after.Binding.Config)
	require.Len(t, conflict.after.Entries, 1)
	_, err := c.prepareExact(other, false, 1)
	require.ErrorContains(t, err, "conflict")
	retry, err := c.prepareWake(lane, wake.Token, 10)
	applyCandidateDelta(t, retry, err)
	require.NotNil(t, retry.Decision.Work)
	require.Equal(t, first, retry.Decision.Work.Config)
	token := retry.Decision.Work.Token

	withdrawn := candidateTestInventory(3, false)
	next := candidateInventory(t, c, withdrawn, 11)
	require.True(t, next.Decision.Revoke)
	require.Nil(t, next.Decision.Work)
	require.Equal(t, candidatePassive, next.after.Enablement)
	require.Equal(t, other, next.after.Binding.Config)
	require.Equal(t, dyncfg.StatusAccepted, next.after.Binding.Health)
	require.False(t, c.valid(lane, token))
	late, err := c.prepareOutcome(lane, token, candidateOutcome{Kind: candidateAdmitted, Listed: true}, 11)
	require.True(t, applyCandidateDelta(t, late, err).Decision.Ignored)
	late, err = c.prepareWake(lane, wake.Token, 20)
	require.True(t, applyCandidateDelta(t, late, err).Decision.Ignored)
	require.Equal(t, other, c.view(lane).Binding.Config)
}

func TestJobIdentityRejectsMismatchedObservation(t *testing.T) {
	first := candidateTestConfig("first", "a").SetModule("one_two").SetName("three")
	other := candidateTestConfig("second", "b").SetModule("one").SetName("two_three")
	require.Equal(t, first.FullName(), other.FullName())
	inventory := candidateTestInventory(1, false, first, other)
	_, err := normalizeCandidateInventory(inventory)
	require.ErrorContains(t, err, "different job")
	inventory.Candidates = nil
	inventory.Module = "wrong"
	_, err = normalizeCandidateInventory(inventory)
	require.ErrorContains(t, err, "lane")
}

func TestJobIdentityHandoffRetiresOldLifecycle(t *testing.T) {
	controller, graph, _, _, _ := newDynCfgJobTestHarness(t)
	first := factoryTestConfig(false).SetSource("first")
	second := factoryTestConfig(false).SetModule("module_job").SetName("module_job").SetSource("second")
	var events []string
	oldHook := &recordingJobConfigLifecycle{events: &events}
	newHook := &recordingJobConfigLifecycle{events: &events}
	creator := controller.modules[first.Module()]
	creator.JobConfigLifecycle = oldHook
	controller.modules[first.Module()] = creator
	creator.JobConfigLifecycle = newHook
	creator.InstancePolicy = collectorapi.InstancePolicySingle
	controller.modules[second.Module()] = creator
	seedDynCfgJobGraphRecord(t, controller, graph, first, dyncfg.StatusAccepted)

	disappeared := candidateTestInventory(2, false, first)
	disappeared.Sources, disappeared.Candidates = nil, nil
	arrived := candidateTestInventory(3, false, second)
	plan, err := controller.PlanInventory(DiscoveredJobInventoryBatch{
		FullName:     first.FullName(),
		Observations: []DiscoveredJobInventory{disappeared, arrived},
	})
	require.NoError(t, err)
	tx, err := plan.Transaction.Prepare(t.Context(), nil, lifecycle.ResourceTransactionScope{ID: first.FullName()}, lifecycle.LongLivedPermit{})
	require.NoError(t, err)
	require.Empty(t, oldHook.removed)
	require.Empty(t, newHook.reconciliations)
	_, err = tx.Apply(t.Context())
	require.NoError(t, err)
	require.Equal(t, []collectorapi.JobConfigIdentity{jobConfigIdentity(first)}, oldHook.removed)
	require.Equal(t, []recordingJobConfigLifecycleReconciliation{{current: jobConfigIdentity(second)}}, newHook.reconciliations)
}
