// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const nodeGUIDC = "44444444-4444-4444-4444-444444444444"

// newReshareHarness runs job h on vnode db (node A, shared as manual:old),
// installed and collecting, and job o of module "other", which declares
// node A shared as manual:other and is refused by the node rule.
func newReshareHarness(t *testing.T) *gateHarness {
	t.Helper()
	h := newAdmissionHarness(t)
	h.consumer.grant("manual:old")
	code, _ := h.addJob("h", `{"update_every":1,"vnode":"db"}`)
	require.Equal(t, 202, code)
	h.waitGraphOf("test_h", dyncfg.StatusRunning)
	h.observeOtherJob(1, nil)
	h.waitNodeConflict("other_o", "test:h")
	h.waitNodeWaiting("other_o", true)
	return h
}

// holdRebuild holds the next Create of module "test": the rebuild of job h
// after a reshare of its vnode stops the installed job and waits there,
// before its outcome (install, or standby for a new unit) commits.
func (h *gateHarness) holdRebuild() (entered <-chan struct{}, release func()) {
	return h.probe.holdCreate()
}

// waitRefusedAgain waits until job id checked the node rule again after
// checks warnings and was refused, and fails when it was admitted instead.
func (h *gateHarness) waitRefusedAgain(id string, checks int, other string) {
	h.t.Helper()
	require.Eventually(h.t, func() bool {
		return len(h.nodeConflicts(id)) > checks || h.generation.dyncfg.NodeHeld(id)
	}, 5*time.Second, time.Millisecond, "%s did not check the node rule again", id)
	require.False(h.t, h.generation.dyncfg.NodeHeld(id), "%s was admitted while the old node is still written", id)
	conflicts := h.nodeConflicts(id)
	assert.Contains(h.t, conflicts[len(conflicts)-1], "job '"+other+"'")
	h.waitNodeWaiting(id, true)
}

// A vnode edit that moves its shared job to another node leaves the job
// writing the old node until its rebuild commits. A job refused on the old
// node is woken by the edit and refused again; the rebuild's commit wakes it,
// and it takes the node.
func TestOwnershipNodeReshareKeepsOldNodeUntilRebuild(t *testing.T) {
	h := newReshareHarness(t)
	checks := len(h.nodeConflicts("other_o"))
	entered, release := h.holdRebuild()
	defer release()

	code, _ := h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDB, `{"name":"old"}`))
	require.Equal(t, 202, code)
	gateReached(t, entered)
	h.waitRefusedAgain("other_o", checks, "test:h")
	h.nodeIndexAgrees()

	release()
	h.waitRegisteredNode("test_h", "manual:old", nodeGUIDB)
	h.waitRegisteredNode("other_o", "manual:other", nodeGUIDA)
	h.waitNodeWaiting("other_o", false)
	h.nodeIndexAgrees()
}

// A vnode edit that keeps the node and changes its sharing: until the rebuild
// commits, the node has the old sharing (the installed job) and the new one
// (the vnode). A job of the new sharing waits for the rebuild; a job of the
// old sharing stays refused after it.
func TestOwnershipNodeReshareSameNodeChangesSharing(t *testing.T) {
	h := newReshareHarness(t)
	checks := len(h.nodeConflicts("other_o"))
	entered, release := h.holdRebuild()
	defer release()

	// The vnode's new unit is job o's unit.
	h.consumer.grant("manual:other")
	code, _ := h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDA, `{"name":"other"}`))
	require.Equal(t, 202, code)
	gateReached(t, entered)
	h.waitRefusedAgain("other_o", checks, "test:h")

	// A job of the old sharing conflicts with the vnode's new sharing.
	require.Equal(t, 202, h.command([]string{"go.d:collector:other", "add", "p"}, `{"update_every":1,"ha":{"name":"old"}}`))
	require.Equal(t, 202, h.command([]string{"go.d:collector:other:p", "enable"}, ""))
	h.waitNodeConflict("other_p", "test:h")
	h.waitNodeWaiting("other_p", true)
	h.nodeIndexAgrees()

	release()
	h.waitRegisteredNode("test_h", "manual:other", nodeGUIDA)
	h.waitRegisteredNode("other_o", "manual:other", nodeGUIDA)
	h.waitNodeWaiting("other_o", false)
	h.waitNodeWaiting("other_p", true)
	require.False(t, h.generation.dyncfg.NodeHeld("other_p"))
	h.nodeIndexAgrees()
}

// An edit of another vnode onto the node a reshared job still writes is
// checked against that job until its rebuild commits.
func TestOwnershipNodeReshareChecksVnodeEditOntoOldNode(t *testing.T) {
	h := newAdmissionHarness(t)
	h.consumer.grant("manual:old")
	code, _ := h.addJob("h", `{"update_every":1,"vnode":"db"}`)
	require.Equal(t, 202, code)
	h.waitGraphOf("test_h", dyncfg.StatusRunning)
	code, _ = h.vnodeCommand("x", dyncfg.CommandAdd, `{"hostname":"x","guid":"`+nodeGUIDC+`"}`)
	require.Equal(t, 202, code)
	code, _ = h.addJob("x1", `{"update_every":1,"vnode":"x"}`)
	require.Equal(t, 202, code)
	h.waitGraphOf("test_x1", dyncfg.StatusRunning)
	entered, release := h.holdRebuild()
	defer release()

	code, _ = h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDB, `{"name":"old"}`))
	require.Equal(t, 202, code)
	gateReached(t, entered)
	onto := `{"hostname":"x","guid":"` + nodeGUIDA + `"}`
	code, body := h.vnodeCommand("x", dyncfg.CommandUpdate, onto)
	require.Equal(t, 400, code, body)
	assert.True(t, strings.Contains(body, "job 'test:h'"), body)
	h.nodeIndexAgrees()

	release()
	h.waitRegisteredNode("test_h", "manual:old", nodeGUIDB)
	code, body = h.vnodeCommand("x", dyncfg.CommandUpdate, onto)
	require.Equal(t, 202, code, body)
	h.nodeIndexAgrees()
}

// A vnode edited away and back before its job's rebuild commits: the job
// writes the vnode's ownership again, and the job refused on its node stays
// refused throughout.
func TestOwnershipNodeReshareEditedBack(t *testing.T) {
	h := newReshareHarness(t)
	checks := len(h.nodeConflicts("other_o"))
	entered, release := h.holdRebuild()
	defer release()

	code, _ := h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDB, `{"name":"old"}`))
	require.Equal(t, 202, code)
	gateReached(t, entered)
	h.waitRefusedAgain("other_o", checks, "test:h")
	checks = len(h.nodeConflicts("other_o"))
	code, _ = h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDA, `{"name":"old"}`))
	require.Equal(t, 202, code)
	h.waitRefusedAgain("other_o", checks, "test:h")
	h.nodeIndexAgrees()

	// The held build read the vnode on node B: it is stale and builds again.
	release()
	h.waitRegisteredNode("test_h", "manual:old", nodeGUIDA)
	h.waitGraphOf("test_h", dyncfg.StatusRunning)
	h.waitNodeWaiting("other_o", true)
	require.False(t, h.generation.dyncfg.NodeHeld("other_o"))
	h.nodeIndexAgrees()
}

// A reshared job whose rebuild cannot proceed (its activation dependency is
// missing) parks, and its stale claim turns dormant: it releases the old
// node, and the job refused there takes it.
func TestOwnershipNodeReshareBlockedRebuildReleasesOldNode(t *testing.T) {
	h := newReshareHarness(t)
	h.probe.dependencyMissing.Store(true)

	code, _ := h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDB, `{"name":"old"}`))
	require.Equal(t, 202, code)
	h.waitNodeHeld("test_h", false)
	h.waitRegisteredNode("other_o", "manual:other", nodeGUIDA)
	h.waitNodeWaiting("other_o", false)
	claim, _ := h.generation.dyncfg.OwnershipClaim("test_h")
	require.True(t, claim == nil || claim.Dormant, "claim %+v", claim)
	h.nodeIndexAgrees()
}

// nodeIndexAgrees waits until the node index is consistent: every job it
// keeps at an old vnode ownership holds a node of that vnode and is reshared
// against it, and its per-node lookup matches.
func (h *gateHarness) nodeIndexAgrees() {
	h.t.Helper()
	if h.generation == nil {
		return
	}
	var last string
	if !assert.Eventually(h.t, func() bool {
		last = h.generation.dyncfg.NodeIndexMismatch()
		return last == ""
	}, 5*time.Second, time.Millisecond) {
		h.t.Fatalf("node index: %s", last)
	}
}
