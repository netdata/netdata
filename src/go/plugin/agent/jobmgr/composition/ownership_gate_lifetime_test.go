// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"fmt"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/joboutput"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/ownershipgate"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/stretchr/testify/require"
)

// The registration of a job lives exactly as long as a claimant of its unit:
// these tests end the last claimant through paths that do not install an
// unshared successor.

func sharedFileJob() confgroup.Config {
	return confgroup.Config{
		"module":              "test",
		"name":                "job",
		"update_every":        1,
		"autodetection_retry": 0,
		"ha":                  map[string]any{"name": gateUnitName},
		"__source_type__":     "user",
		"__source__":          "test",
		"__provider__":        "test",
	}
}

func (h *gateHarness) waitUnregistered() {
	h.t.Helper()
	require.Eventually(
		h.t,
		func() bool { _, ok := h.consumer.registered(gateJobID); return !ok },
		5*time.Second,
		time.Millisecond,
		"the job's registration was not released",
	)
}

// A reload that turns sharing off and fails Check ends the claim at once,
// with no clock advance: the failed build resolved the job as unshared,
// whether it fails for good or retries.
func TestOwnershipLifetimeUnsharedFailedReplayReleases(t *testing.T) {
	tests := map[string]struct {
		retry  int
		status dyncfg.Status
	}{
		"no retry": {
			retry:  0,
			status: dyncfg.StatusFailed,
		},
		"automatic retry": {
			retry:  1,
			status: dyncfg.StatusFailed,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			shared := sharedFileJob()
			h := newGateHarness(t, shared)
			h.consumer.grant(gateUnitID)
			h.running()
			h.stopRun()

			unshared, err := shared.Clone()
			require.NoError(t, err)
			unshared["ha"] = map[string]any{"enabled": false}
			unshared["autodetection_retry"] = test.retry
			h.probe.failCheck.Store(true)
			h.startRun(unshared)
			h.waitGraph(test.status)
			h.waitUnregistered()
			h.claimsAgree()
		})
	}
}

// observeCandidates commits one inventory of the job's discovered candidates.
func (h *gateHarness) observeCandidates(version uint64, candidates ...joboutput.DiscoveredJobCandidate) {
	h.t.Helper()
	h.observeInventory(version, false, candidates...)
}

// observeInventory commits one inventory of the job's discovered candidates;
// autoEnable enables the job the way a discovery source does.
func (h *gateHarness) observeInventory(version uint64, autoEnable bool, candidates ...joboutput.DiscoveredJobCandidate) {
	h.t.Helper()
	h.observeInventoryOf("test", "job", version, autoEnable, candidates...)
}

// observeInventoryOf commits one inventory of the discovered candidates of
// the job id.
func (h *gateHarness) observeInventoryOf(module, name string, version uint64, autoEnable bool, candidates ...joboutput.DiscoveredJobCandidate) {
	h.t.Helper()
	id := (confgroup.Config{"module": module, "name": name}).FullName()
	sources := map[string]uint64{}
	for _, candidate := range candidates {
		sources[candidate.Source] = 1
	}
	plan, err := h.generation.dyncfg.PlanInventory(joboutput.DiscoveredJobInventoryBatch{
		FullName: id,
		Observations: []joboutput.DiscoveredJobInventory{{
			FullName:   id,
			Module:     module,
			Name:       name,
			Version:    version,
			Sources:    sources,
			Candidates: candidates,
			AutoEnable: autoEnable,
		}},
	})
	require.NoError(h.t, err)
	require.NoError(h.t, h.generation.kernel.SubmitPreparedAndWait(h.t.Context(), jobmgr.Request{
		UID:     fmt.Sprintf("lifetime-inventory-%s-%d", id, version),
		LaneKey: id,
		Source:  lifecycle.SourceJobManager,
		Route:   "internal/discovery/inventory",
	}, plan))
}

// waitingSibling enables a job whose preferred candidate is unshared and
// fails Check for good, while its shared sibling waits for ownership as the
// recovery candidate: the sibling is the only claimant of the unit.
func (h *gateHarness) waitingSibling() (preferred, sibling joboutput.DiscoveredJobCandidate) {
	h.t.Helper()
	h.probe.failCheck.Store(true)
	config := func(source string) confgroup.Config {
		return confgroup.Config{
			"module":              "test",
			"name":                "job",
			"update_every":        1,
			"autodetection_retry": 0,
		}.SetSource(source).SetSourceType(confgroup.TypeUser).SetProvider("test")
	}
	shared := config("sibling")
	shared["ha"] = map[string]any{"name": gateUnitName}
	preferred = joboutput.DiscoveredJobCandidate{
		Config:      config("preferred"),
		Source:      "a",
		Incarnation: 1,
	}
	sibling = joboutput.DiscoveredJobCandidate{
		Config:      shared,
		Source:      "b",
		Incarnation: 1,
	}
	h.observeCandidates(1, preferred, sibling)
	require.Equal(h.t, 202, h.command([]string{gateExternal, "enable"}, ""))
	h.waitGraph(dyncfg.StatusFailed)
	h.waitRegistered()
	h.noMoreProbes(1, 1)
	return preferred, sibling
}

// Withdrawing the waiting sibling's source ends the claim even though the
// public job, bound to the failed preferred candidate, does not change.
func TestOwnershipLifetimeWithdrawnWaitingCandidateReleases(t *testing.T) {
	h := newGateHarness(t)
	preferred, _ := h.waitingSibling()

	h.observeCandidates(2, preferred)
	h.waitUnregistered()
	require.Equal(t, dyncfg.StatusFailed.String(), h.graphStatus(), "the public job stays")
}

// Withdrawing the preferred binding hides the public job, but the waiting
// sibling still claims the unit and collects once this member owns it.
func TestOwnershipLifetimeWithdrawnBindingKeepsWaitingCandidate(t *testing.T) {
	h := newGateHarness(t)
	_, sibling := h.waitingSibling()

	h.observeCandidates(2, sibling)
	h.claimsAgree()
	claim, _ := h.generation.dyncfg.OwnershipClaim(gateJobID)
	require.NotNil(t, claim, "the waiting sibling lost its claim")
	require.False(t, claim.Dormant)
	require.Zero(t, h.consumer.released(gateJobID))

	h.probe.failCheck.Store(false)
	h.consumer.grant(gateUnitID)
	h.running()
}

// An ENABLE whose build resolves the job as unshared and fails Check with a
// retry releases the unit at once: the adopted failure carries the build's
// resolution.
func TestOwnershipLifetimeUnsharedFailedCommandReleases(t *testing.T) {
	h := newGateHarness(t)
	h.addShared("")
	h.consumer.grant(gateUnitID)
	h.running()
	require.Equal(t, 202, h.command([]string{"go.d:collector:test", "add", "job"},
		`{"update_every":1,"autodetection_retry":1,"ha":{"enabled":false}}`))
	h.waitGraph(dyncfg.StatusAccepted)

	h.probe.failCheck.Store(true)
	require.Equal(t, 202, h.command([]string{gateExternal, "enable"}, ""))
	h.waitGraph(dyncfg.StatusFailed)
	h.waitUnregistered()
	h.claimsAgree()
}

// A template ADD over a running shared job is Passive: nobody is known to
// collect the unit, so the claim is dormant and ends at its deadline unless an
// ENABLE follows.
func TestOwnershipLifetimePassiveAdd(t *testing.T) {
	tests := map[string]struct {
		enable     bool
		registered bool
	}{
		"released at the deadline": {
			enable:     false,
			registered: false,
		},
		"kept by an ENABLE within the grace": {
			enable:     true,
			registered: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			h := newGateHarness(t)
			h.addShared("")
			h.consumer.grant(gateUnitID)
			h.running()

			require.Equal(t, 202, h.command([]string{"go.d:collector:test", "add", "job"},
				`{"update_every":1,"ha":{"name":"`+gateUnitName+`"}}`))
			h.waitGraph(dyncfg.StatusAccepted)
			require.False(t, h.generation.dyncfg.ActivationEnabled(gateJobID))
			_, registered := h.consumer.registered(gateJobID)
			require.True(t, registered, "the Passive claim is dormant, not released")

			if test.enable {
				require.Equal(t, 202, h.command([]string{gateExternal, "enable"}, ""))
				h.running()
			}
			h.advance(ownershipgate.DormantClaimGrace)
			if test.registered {
				require.Never(t, func() bool { _, ok := h.consumer.registered(gateJobID); return !ok },
					100*time.Millisecond, time.Millisecond)
				require.Zero(t, h.consumer.released(gateJobID))
			} else {
				h.waitUnregistered()
				// The record's next commit finds no registration and keeps no claim.
				require.Equal(t, 200, h.command([]string{gateExternal, "disable"}, ""))
				claim, _ := h.generation.dyncfg.OwnershipClaim(gateJobID)
				require.Nil(t, claim)
			}
			h.claimsAgree()
		})
	}
}

// Two jobs share one unit: withdrawing one leaves the other's registration.
func TestOwnershipLifetimeSharedUnitSurvivesOneJob(t *testing.T) {
	h := newGateHarness(t)
	h.addShared("")
	h.consumer.grant(gateUnitID)
	h.running()
	require.Equal(t, 202, h.command([]string{"go.d:collector:test", "add", "job2"},
		`{"update_every":1,"ha":{"name":"`+gateUnitName+`"}}`))
	require.Equal(t, 202, h.command([]string{"go.d:collector:test:job2", "enable"}, ""))
	require.Eventually(t, func() bool { return h.consumer.isCollecting("test_job2") }, 5*time.Second, time.Millisecond)

	require.Equal(t, 200, h.command([]string{"go.d:collector:test:job2", "disable"}, ""))
	require.Eventually(t, func() bool { _, ok := h.consumer.registered("test_job2"); return !ok },
		5*time.Second, time.Millisecond)
	_, registered := h.consumer.registered(gateJobID)
	require.True(t, registered, "the other job still holds the unit")
	require.Zero(t, h.consumer.released(gateJobID))
}

// A claimant that needs no operator action keeps its unit: a shared job in
// automatic retry, an UPDATE that keeps the unit and a RESTART are never
// released.
func TestOwnershipLifetimeClaimantKeepsUnit(t *testing.T) {
	running := func(h *gateHarness) {
		h.addShared(`,"autodetection_retry":1`)
		h.consumer.grant(gateUnitID)
		h.running()
	}
	tests := map[string]func(h *gateHarness){
		"automatic retry after a failed Check": func(h *gateHarness) {
			h.probe.failCheck.Store(true)
			h.addShared(`,"autodetection_retry":1`)
			h.consumer.grant(gateUnitID)
			h.waitGraph(dyncfg.StatusFailed)
			h.advance(2 * ownershipgate.DormantClaimGrace)
		},
		"stock job in automatic retry, hidden after a failed Check": func(h *gateHarness) {
			h.probe.failCheck.Store(true)
			stock := confgroup.Config{
				"module":              "test",
				"name":                "job",
				"update_every":        1,
				"autodetection_retry": 1,
				"ha":                  map[string]any{"name": gateUnitName},
			}.SetSource("stock").SetSourceType(confgroup.TypeStock).SetProvider("test")
			h.consumer.grant(gateUnitID)
			h.observeCandidates(1, joboutput.DiscoveredJobCandidate{
				Config:      stock,
				Source:      "s",
				Incarnation: 1,
			})
			require.Equal(h.t, 202, h.command([]string{gateExternal, "enable"}, ""))
			// The second Check is the retry, scheduled after the failure commits.
			require.Eventually(h.t, func() bool {
				h.tick(1)
				return h.probe.checks.Load() >= 2
			}, 10*time.Second, time.Millisecond)
		},
		"UPDATE with the same unit": func(h *gateHarness) {
			running(h)
			require.Equal(h.t, 202, h.command([]string{gateExternal, "update"},
				`{"update_every":2,"autodetection_retry":1,"ha":{"name":"`+gateUnitName+`"}}`))
			h.running()
		},
		"RESTART": func(h *gateHarness) {
			running(h)
			require.Equal(h.t, 200, h.command([]string{gateExternal, "restart"}, ""))
			h.running()
		},
	}
	for name, scenario := range tests {
		t.Run(name, func(t *testing.T) {
			h := newGateHarness(t)
			scenario(h)
			_, registered := h.consumer.registered(gateJobID)
			require.True(t, registered)
			require.Zero(t, h.consumer.released(gateJobID), "the unit was released on the way")
			h.claimsAgree()
		})
	}
}

// A changed claimant's build in flight keeps a dormant claim's deadline: an
// ENABLE of an ADD with another configuration over a running shared job,
// whose build does not resolve within the grace, cannot hold the unit past
// the bound. The build's resolution claims the unit again.
func TestOwnershipLifetimePendingBuildKeepsDeadline(t *testing.T) {
	h := newGateHarness(t)
	h.addShared("")
	h.consumer.grant(gateUnitID)
	h.running()
	require.Equal(t, 202, h.command([]string{"go.d:collector:test", "add", "job"},
		`{"update_every":2,"ha":{"name":"`+gateUnitName+`"}}`))
	h.waitGraph(dyncfg.StatusAccepted)

	entered, release := h.probe.holdCreate()
	defer release()
	require.Equal(t, 202, h.command([]string{gateExternal, "enable"}, ""))
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the enabled job was not built")
	}
	h.advance(ownershipgate.DormantClaimGrace)
	h.waitUnregistered()

	release()
	h.running()
	_, registered := h.consumer.registered(gateJobID)
	require.True(t, registered, "the build's resolution claims the unit")
	h.claimsAgree()
}
