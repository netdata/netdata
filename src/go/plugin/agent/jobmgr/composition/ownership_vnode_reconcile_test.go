// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"maps"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/joboutput"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A job in automatic retry backoff keeps the unit its last build resolved. A
// commit that reshares its vnode rebuilds it at once, so the member stands by
// for the new unit; an edit that keeps the sharing leaves the retry deadline.
func TestOwnershipNodeVnodeReshareDuringRetryBackoff(t *testing.T) {
	tests := map[string]struct {
		payload  string
		rebuilds bool
	}{
		"reshare": {
			payload:  vnodePayload(nodeGUIDA, `{"name":"new"}`),
			rebuilds: true,
		},
		"node change": {
			payload:  vnodePayload(nodeGUIDB, `{"name":"old"}`),
			rebuilds: true,
		},
		"hostname edit": {
			payload: `{"hostname":"db2","guid":"` + nodeGUIDA + `","stale_after":"60s","ha":{"name":"old"}}`,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			h := newGateHarness(t)
			code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, `{"name":"old"}`))
			require.Equal(t, 202, code)
			h.consumer.grant("manual:old")
			h.addJob("job", `{"update_every":1,"vnode":"db","autodetection_retry":3600,"option_str":"`+unreachableOption+`"}`)
			h.waitGraph(dyncfg.StatusFailed)
			h.waitRegisteredNode(gateJobID, "manual:old", nodeGUIDA)
			inits := h.probe.inits.Load()

			code, _ = h.vnodeCommand("db", dyncfg.CommandUpdate, test.payload)
			require.Equal(t, 202, code)
			if !test.rebuilds {
				assert.Never(t, func() bool { return h.probe.inits.Load() != inits }, 200*time.Millisecond,
					10*time.Millisecond, "the job was rebuilt before its retry deadline")
				h.waitRegisteredNode(gateJobID, "manual:old", nodeGUIDA)
				h.claimsAgree()
				return
			}
			// No scheduler tick runs: the rebuild does not wait for the
			// retry deadline.
			switch name {
			case "reshare":
				h.waitRegisteredNode(gateJobID, "manual:new", nodeGUIDA)
			default:
				h.waitRegisteredNode(gateJobID, "manual:old", nodeGUIDB)
			}
			h.claimsAgree()
		})
	}
}

// A claim held again after a reload holds its unit and no node until a build
// passes the node rule. A job whose rebuild fails into retry backoff keeps
// that claim; a commit that reshares its vnode rebuilds it at once, as it
// does a job holding the node.
func TestOwnershipNodeVnodeReshareRebuildsClaimWithoutNode(t *testing.T) {
	job := confgroup.Config{
		"module":              "test",
		"name":                "job",
		"update_every":        1,
		"vnode":               "db",
		"autodetection_retry": 3600,
	}.SetSource("test").SetSourceType(confgroup.TypeUser).SetProvider("test")
	h := newGateHarness(t, job)
	code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, `{"name":"old"}`))
	require.Equal(t, 202, code)
	h.consumer.grant("manual:old")
	h.waitGraph(dyncfg.StatusRunning)

	h.stopRun()
	h.probe.failCheck.Store(true)
	h.startRun(job)
	code, _ = h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, `{"name":"old"}`))
	require.Equal(t, 202, code)
	h.waitGraph(dyncfg.StatusFailed)
	// The graph can show failure while the claim carried across reload is
	// still dormant. The job publishes the failure after reconciling the claim.
	h.waitPublished(dyncfg.StatusFailed)
	h.waitRegisteredNode(gateJobID, "manual:old", nodeGUIDA)
	claim, _ := h.generation.dyncfg.OwnershipClaim(gateJobID)
	require.True(t, claim.HoldsUnit() && !claim.HoldsNode() && !claim.Dormant, "claim %+v", claim)

	// No scheduler tick runs: the rebuild does not wait for the retry
	// deadline.
	code, _ = h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDA, `{"name":"new"}`))
	require.Equal(t, 202, code)
	h.waitRegisteredNode(gateJobID, "manual:new", nodeGUIDA)
	h.claimsAgree()
}

// A job parked on a missing dependency keeps the claim its last build
// resolved. A reshare of its vnode wakes it; the build parks again without
// resolving anything, and the stale claim turns dormant: the member no longer
// holds the old unit or the node.
func TestOwnershipNodeVnodeReshareWhileParkedOnDependency(t *testing.T) {
	h := newGateHarnessWith(t, func(p *gateProbe) { p.activationDependencies = true })
	code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, `{"name":"old"}`))
	require.Equal(t, 202, code)
	h.consumer.grant("manual:old")
	code, _ = h.addJob("job", `{"update_every":1,"vnode":"db"}`)
	require.Equal(t, 202, code)
	h.waitGraph(dyncfg.StatusRunning)

	// The member loses the unit while the dependency is missing: the job
	// stops, and its rebuild parks with the claim held.
	h.probe.dependencyMissing.Store(true)
	h.consumer.lose("manual:old")
	h.waitGraph(dyncfg.StatusAccepted)
	require.Eventually(t, func() bool { return !h.consumer.isCollecting(gateJobID) }, 5*time.Second, time.Millisecond)
	h.waitNodeHeld(gateJobID, true)
	claim, _ := h.generation.dyncfg.OwnershipClaim(gateJobID)
	require.False(t, claim.Dormant)

	code, _ = h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDA, `{"name":"new"}`))
	require.Equal(t, 202, code)
	h.waitNodeHeld(gateJobID, false)
	var last *joboutput.OwnershipClaim
	if !assert.Eventually(t, func() bool {
		last, _ = h.generation.dyncfg.OwnershipClaim(gateJobID)
		return last != nil && last.Dormant && last.Unit.ID == "manual:old"
	}, 5*time.Second, time.Millisecond) {
		t.Fatalf("the stale claim is held: %+v; graph %s; registered %v", last, h.graphStatus(), func() any { u, ok := h.consumer.registered(gateJobID); return []any{u.ID, ok} }())
	}
	h.waitGraph(dyncfg.StatusAccepted)
	h.claimsAgree()
}

// A job refused by the node rule checks again on every change that can end
// the conflict, a vnode removal included: the removed vnode's node may be the
// one a retiring job still holds.
func TestOwnershipNodeRemoveVnodeWakesRefusedJob(t *testing.T) {
	h := newAdmissionHarness(t)
	code, _ := h.vnodeCommand("x", dyncfg.CommandAdd, `{"hostname":"x","guid":"`+nodeGUIDB+`"}`)
	require.Equal(t, 202, code)
	h.consumer.grant("manual:old")
	code, _ = h.addJob("h", `{"update_every":1,"vnode":"db"}`)
	require.Equal(t, 202, code)
	h.waitGraphOf("test_h", dyncfg.StatusRunning)
	h.observeOtherJob(1, nil)
	h.waitNodeConflict("other_o", "test:h")
	require.Eventually(t, func() bool { waiting, _ := h.generation.dyncfg.NodeWaiting("other_o"); return waiting },
		5*time.Second, time.Millisecond)
	checks := len(h.nodeConflicts("other_o"))

	code, _ = h.vnodeCommand("x", dyncfg.CommandRemove, "")
	require.Equal(t, 200, code)
	require.Eventually(t, func() bool { return len(h.nodeConflicts("other_o")) > checks }, 5*time.Second,
		time.Millisecond, "the refused job did not check again")
}

// A job is in the node index's waiting set exactly while its committed claim
// is a node refusal: it leaves with a commit that is not one.
func TestOwnershipNodeWaitersLeaveWithTheirClaim(t *testing.T) {
	tests := map[string]func(h *gateHarness){
		"removed": func(h *gateHarness) { h.observeInventoryOf("other", "o", 2, true) },
		"disabled": func(h *gateHarness) {
			require.Equal(h.t, 200, h.command([]string{"go.d:collector:other:o", "disable"}, ""))
			h.waitGraphOf("other_o", dyncfg.StatusDisabled)
		},
		"superseded": func(h *gateHarness) {
			h.observeOtherJob(2, map[string]any{"ha": map[string]any{"enabled": false}})
			h.waitGraphOf("other_o", dyncfg.StatusRunning)
		},
		"admitted when the holder leaves": func(h *gateHarness) {
			require.Equal(h.t, 200, h.command([]string{"go.d:collector:test:h", "disable"}, ""))
			h.waitRegisteredNode("other_o", "manual:other", nodeGUIDA)
		},
	}
	for name, leave := range tests {
		t.Run(name, func(t *testing.T) {
			h := newAdmissionHarness(t)
			h.consumer.grant("manual:old")
			code, _ := h.addJob("h", `{"update_every":1,"vnode":"db"}`)
			require.Equal(t, 202, code)
			h.waitGraphOf("test_h", dyncfg.StatusRunning)
			h.observeOtherJob(1, nil)
			h.waitNodeConflict("other_o", "test:h")
			h.waitNodeWaiting("other_o", true)

			leave(h)
			h.waitNodeWaiting("other_o", false)
		})
	}
}

// A refused job stays waiting across a commit that leaves its activation
// parked on the conflict, such as a new lower-priority source of the same
// job: it is admitted once the holder leaves.
func TestOwnershipNodeRefusalSurvivesUnrelatedCommit(t *testing.T) {
	h := newAdmissionHarness(t)
	h.consumer.grant("manual:old")
	code, _ := h.addJob("h", `{"update_every":1,"vnode":"db"}`)
	require.Equal(t, 202, code)
	h.waitGraphOf("test_h", dyncfg.StatusRunning)
	h.observeOtherJob(1, nil)
	h.waitNodeConflict("other_o", "test:h")
	h.waitNodeWaiting("other_o", true)

	user := otherJobConfig()
	stock := otherJobConfig().SetSource("b").SetSourceType(confgroup.TypeStock)
	h.observeInventoryOf("other", "o", 2, true,
		joboutput.DiscoveredJobCandidate{Config: user, Source: "a", Incarnation: 1},
		joboutput.DiscoveredJobCandidate{Config: stock, Source: "b", Incarnation: 1})
	h.waitNodeWaiting("other_o", true)

	require.Equal(t, 200, h.command([]string{"go.d:collector:test:h", "disable"}, ""))
	h.waitRegisteredNode("other_o", "manual:other", nodeGUIDA)
}

// observeOtherJob discovers job o of module "other", which declares the node
// of vnode db and is shared as manual:other, with extra options.
func (h *gateHarness) observeOtherJob(version uint64, extra map[string]any) {
	h.t.Helper()
	config := otherJobConfig()
	maps.Copy(config, extra)
	h.observeInventoryOf("other", "o", version, true, joboutput.DiscoveredJobCandidate{
		Config:      config,
		Source:      "a",
		Incarnation: 1,
	})
}

// waitNodeWaiting waits until the node index holds the job as waiting, or
// not, and its record's claim is a node refusal exactly then.
func (h *gateHarness) waitNodeWaiting(id string, want bool) {
	h.t.Helper()
	require.Eventually(h.t, func() bool {
		waiting, refused := h.generation.dyncfg.NodeWaiting(id)
		return waiting == want && refused == want
	}, 5*time.Second, time.Millisecond, "waiting of %s, want %v", id, want)
}

// otherJobConfig is the user configuration of job o of module "other".
func otherJobConfig() confgroup.Config {
	return confgroup.Config{
		"module":       "other",
		"name":         "o",
		"update_every": 1,
		"ha":           map[string]any{"name": "other"},
	}.SetSource("a").SetSourceType(confgroup.TypeUser).SetProvider("test")
}

// A standby job whose vnode is reshared builds again, and its stale claim stays
// held with the node until that build resolves the new one: a commit that
// starts no work meanwhile, such as an inventory that adds a lower-priority
// candidate, does not turn it dormant. This holds for a parked ownership wait
// the reshare wakes, and for the wait a secret store change keeps while it
// rebuilds the job.
func TestOwnershipNodeReshareKeepsClaimWhileWaitBuilds(t *testing.T) {
	tests := map[string]struct {
		storeChange bool
	}{
		"woken ownership wait":      {},
		"wait kept by store change": {storeChange: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			h := newGateHarnessWithStore(t)
			code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, `{"name":"old"}`))
			require.Equal(t, 202, code)
			preferred := storeVnodeCandidate("a")
			h.observeInventory(1, true, preferred)
			h.waitRegisteredNode(gateJobID, "manual:old", nodeGUIDA)
			h.waitPublished(dyncfg.StatusStandby)

			entered, release := h.probe.holdCreate()
			t.Cleanup(release)
			if test.storeChange {
				update := h.submit([]string{"go.d:secretstore:vault:main", "update"}, `{"value":"new"}`)
				gateReached(t, entered)
				h.output.waitContains(t, "FUNCTION_RESULT_BEGIN "+update+" ")
			}
			code, _ = h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDA, `{"name":"new"}`))
			require.Equal(t, 202, code)
			if !test.storeChange {
				gateReached(t, entered)
			}

			h.observeInventory(2, true, preferred, storeVnodeCandidate("b"))
			claim, _ := h.generation.dyncfg.OwnershipClaim(gateJobID)
			require.NotNil(t, claim)
			assert.False(t, claim.Dormant, "the claim turned dormant while its build runs")
			assert.True(t, claim.HoldsNode(), "the claim released its node while its build runs")

			release()
			h.waitRegisteredNode(gateJobID, "manual:new", nodeGUIDA)
			h.claimsAgree()
		})
	}
}

// storeVnodeCandidate is a discovered candidate of the job on vnode db whose
// option reads the vault store.
func storeVnodeCandidate(source string) joboutput.DiscoveredJobCandidate {
	return joboutput.DiscoveredJobCandidate{
		Config: confgroup.Config{
			"module":       "test",
			"name":         "job",
			"update_every": 1,
			"vnode":        "db",
			"option_str":   "${store:vault:main:key}",
		}.SetSource(source).SetSourceType(confgroup.TypeUser).SetProvider("test"),
		Source:      source,
		Incarnation: 1,
	}
}
