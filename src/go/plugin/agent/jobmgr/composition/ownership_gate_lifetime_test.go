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

// A reload that turns sharing off and fails Check with no retry leaves no
// claimant: the build resolved the job as unshared and it failed for good.
func TestOwnershipLifetimeUnsharedFailedReplayReleases(t *testing.T) {
	shared := sharedFileJob()
	h := newGateHarness(t, shared)
	h.consumer.grant(gateUnitID)
	h.running()
	h.stopRun()

	unshared, err := shared.Clone()
	require.NoError(t, err)
	unshared["ha"] = map[string]any{"enabled": false}
	h.probe.failCheck.Store(true)
	h.startRun(unshared)
	h.waitGraph(dyncfg.StatusFailed)
	h.waitUnregistered()
}

// A recovery candidate waiting for ownership is the only claimant of the unit.
// Withdrawing its source ends the claim even though the public job, bound to
// the failed preferred candidate, does not change.
func TestOwnershipLifetimeWithdrawnWaitingCandidateReleases(t *testing.T) {
	h := newGateHarness(t)
	h.probe.failCheck.Store(true)
	config := func(source string) confgroup.Config {
		return confgroup.Config{
			"module":              "test",
			"name":                "job",
			"update_every":        1,
			"autodetection_retry": 0,
		}.SetSource(source).SetSourceType(confgroup.TypeUser).SetProvider("test")
	}
	preferred, sibling := config("preferred"), config("sibling")
	sibling["ha"] = map[string]any{"name": gateUnitName}
	a := joboutput.DiscoveredJobCandidate{
		Config:      preferred,
		Source:      "a",
		Incarnation: 1,
	}
	b := joboutput.DiscoveredJobCandidate{
		Config:      sibling,
		Source:      "b",
		Incarnation: 1,
	}
	observe := func(version uint64, candidates ...joboutput.DiscoveredJobCandidate) {
		t.Helper()
		sources := map[string]uint64{}
		for _, candidate := range candidates {
			sources[candidate.Source] = 1
		}
		plan, err := h.generation.dyncfg.PlanInventory(joboutput.DiscoveredJobInventoryBatch{
			FullName: gateJobID,
			Observations: []joboutput.DiscoveredJobInventory{{
				FullName:   gateJobID,
				Version:    version,
				Sources:    sources,
				Candidates: candidates,
			}},
		})
		require.NoError(t, err)
		require.NoError(t, h.generation.kernel.SubmitPreparedAndWait(t.Context(), jobmgr.Request{
			UID:     fmt.Sprintf("lifetime-inventory-%d", version),
			LaneKey: gateJobID,
			Source:  lifecycle.SourceJobManager,
			Route:   "internal/discovery/inventory",
		}, plan))
	}

	observe(1, a, b)
	require.Equal(t, 202, h.command([]string{gateExternal, "enable"}, ""))
	h.waitGraph(dyncfg.StatusFailed)
	h.waitRegistered()
	h.noMoreProbes(1, 1)

	observe(2, a)
	h.waitUnregistered()
	require.Equal(t, dyncfg.StatusFailed.String(), h.graphStatus(), "the public job stays")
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
