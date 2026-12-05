// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/joboutput"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The first activation of a discovered job whose module validates activation
// dependencies admits its binding, and admission yields the job graph claim.
// Each case changes what the job's ownership decision reads while admission
// waits: the vnode is reshared, or another job claims or releases the node.
// The commit must apply a decision made after that change.
func TestOwnershipAdmissionYieldMatrix(t *testing.T) {
	type outcome struct {
		setup   func(h *gateHarness)
		version uint64         // of the discovered inventory the change waits in
		job     map[string]any // the discovered job's options at that version
	}
	// running installs the job: it waits in standby until its unit is
	// granted. A later configuration change is a changed binding again.
	running := func(h *gateHarness) {
		h.observeAdmissionJob(1, nil)
		h.waitRegisteredNode(gateJobID, "manual:old", nodeGUIDA)
		h.consumer.grant("manual:old")
		h.waitGraphOf(gateJobID, dyncfg.StatusRunning)
	}
	outcomes := map[string]outcome{
		// The unit is not collected: the job commits the standby wait.
		"standby": {version: 1},
		// Another job holds the node with another sharing: the job is
		// refused and waits.
		"node conflict wait": {
			version: 1,
			setup:   func(h *gateHarness) { h.addOtherHolder() },
		},
		// The running job's new configuration fails Check: the job fails
		// with retry. A first activation never fails Check: an unregistered
		// unit waits in standby before Init.
		"failed with retry": {
			setup:   running,
			version: 2,
			job: map[string]any{
				"autodetection_retry": 3600,
				"option_str":          unreachableOption,
			},
		},
		// The running job's new configuration installs through adoption,
		// which already decides after admission.
		"install": {
			setup:   running,
			version: 2,
			job:     map[string]any{"update_every": 2},
		},
	}
	changes := map[string]struct {
		change func(h *gateHarness, outcome string)
		check  func(h *gateHarness, outcome string, mark int)
		skip   []string
	}{
		"vnode reshare": {
			change: func(h *gateHarness, _ string) {
				code, _ := h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDB, `{"name":"new"}`))
				require.Equal(h.t, 202, code)
			},
			check: func(h *gateHarness, outcome string, mark int) {
				h.waitRegisteredNode(gateJobID, "manual:new", nodeGUIDB)
				assert.Empty(h.t, h.nodeConflicts(gateJobID), "the job was refused for the vnode it no longer has")
				if outcome != "install" {
					// The running job is registered with the old unit
					// until its rebuild commits.
					assert.NotContains(h.t, h.consumer.setUnits(mark), "manual:old", "the unit of the old vnode was registered")
				}
			},
		},
		"node holder": {
			// A running job holds the node: no other job can claim it.
			skip: []string{"install", "failed with retry"},
			change: func(h *gateHarness, outcome string) {
				if outcome == "node conflict wait" {
					// The holder leaves.
					require.Equal(h.t, 200, h.command([]string{"go.d:collector:other:o", "disable"}, ""))
					return
				}
				h.addOtherHolder()
			},
			check: func(h *gateHarness, outcome string, _ int) {
				switch outcome {
				case "node conflict wait":
					h.waitRegisteredNode(gateJobID, "manual:old", nodeGUIDA)
					assert.Empty(h.t, h.nodeConflicts(gateJobID), "the job was refused for a holder that left")
				case "standby":
					h.waitNodeConflict(gateJobID, "other:o")
					require.False(h.t, h.generation.dyncfg.NodeHeld(gateJobID), "two jobs shared differently hold one node")
					// The job wakes when the holder leaves.
					require.Equal(h.t, 200, h.command([]string{"go.d:collector:other:o", "disable"}, ""))
					h.waitRegisteredNode(gateJobID, "manual:old", nodeGUIDA)
				}
			},
		},
	}
	for outcomeName, outcome := range outcomes {
		for changeName, change := range changes {
			if slices.Contains(change.skip, outcomeName) {
				continue
			}
			t.Run(outcomeName+"/"+changeName, func(t *testing.T) {
				h := newAdmissionHarness(t)
				if outcome.setup != nil {
					outcome.setup(h)
				}
				lifecycle := h.probe.lifecycleMark()
				entered, release := h.probe.holdAdmission()
				defer release()
				h.observeAdmissionJob(outcome.version, outcome.job)
				gateReached(t, entered)

				mark := len(h.consumer.setUnits(0))
				change.change(h, outcomeName)
				release()
				change.check(h, outcomeName, mark)
				h.claimsAgree()

				// Every changed-binding activation admits its binding once,
				// before it decides: never twice without a build between.
				events := h.probe.lifecycleSince(lifecycle)
				assert.Contains(t, events, "BA", "builds and admissions: %s", events)
				assert.NotContains(t, events, "AA", "builds and admissions: %s", events)
			})
		}
	}
}

// When the node index changes between an ownership decision and its commit,
// the decision is not committed: the job builds again and decides anew.
func TestOwnershipEpochMismatchRebuilds(t *testing.T) {
	h := newGateHarness(t)
	code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, `{"name":"`+gateUnitName+`"}`))
	require.Equal(t, 202, code)
	h.consumer.grant(gateUnitID)

	// Another vnode's ownership changes inside the deciding read.
	moved := func() {
		h.generation.dyncfg.VnodeCommitted("elsewhere", nil, &vnodes.Config{
			VirtualNode: vnodes.VirtualNode{
				Name: "elsewhere",
				GUID: nodeGUIDB,
			},
		})
	}
	h.check.onDecide.Store(&moved)
	h.addJob("job", `{"update_every":1,"vnode":"db"}`)
	h.running()
	require.Nil(t, h.check.onDecide.Load(), "the deciding read did not run")
	h.noMoreProbes(2, 2)
	h.claimsAgree()
}

func newAdmissionHarness(t *testing.T) *gateHarness {
	t.Helper()
	other := &gateProbe{}
	guid := nodeGUIDA
	other.nodeGUID.Store(&guid)
	h := newGateHarnessWithModules(t, func(p *gateProbe) { p.activationDependencies = true },
		collectorapi.Registry{"other": other.creator()})
	code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, `{"name":"old"}`))
	require.Equal(t, 202, code)
	return h
}

// observeAdmissionJob discovers the job reporting into vnode db, with extra
// options.
func (h *gateHarness) observeAdmissionJob(version uint64, extra map[string]any) {
	h.t.Helper()
	config := confgroup.Config{
		"module":       "test",
		"name":         "job",
		"update_every": 1,
		"vnode":        "db",
	}.SetSource("a").SetSourceType(confgroup.TypeUser).SetProvider("test")
	maps.Copy(config, extra)
	h.observeInventory(version, true, joboutput.DiscoveredJobCandidate{
		Config:      config,
		Source:      "a",
		Incarnation: 1,
	})
}

// addOtherHolder adds a job of module "other" that declares the node of vnode
// db and is shared as manual:other, and waits until it holds the node.
func (h *gateHarness) addOtherHolder() {
	h.t.Helper()
	require.Equal(h.t, 202, h.command([]string{"go.d:collector:other", "add", "o"}, `{"update_every":1,"ha":{"name":"other"}}`))
	require.Equal(h.t, 202, h.command([]string{"go.d:collector:other:o", "enable"}, ""))
	h.waitRegisteredNode("other_o", "manual:other", nodeGUIDA)
	require.Eventually(h.t, func() bool { return h.generation.dyncfg.NodeHeld("other_o") }, 5*time.Second, time.Millisecond)
}
