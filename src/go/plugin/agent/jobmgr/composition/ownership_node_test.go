// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	nodeGUIDA = "22222222-2222-2222-2222-222222222222"
	nodeGUIDB = "33333333-3333-3333-3333-333333333333"
)

// vnodePayload is a DynCfg vnode payload; ha is a JSON option or "".
func vnodePayload(guid, ha string) string {
	payload := `{"hostname":"db","guid":"` + guid + `"`
	if ha != "" {
		payload += `,"stale_after":"60s","ha":` + ha
	}
	return payload + `}`
}

func (h *gateHarness) vnodeCommand(name string, command dyncfg.Command, payload string) (int, string) {
	h.t.Helper()
	args := []string{"go.d:vnode:" + name, string(command)}
	if command == dyncfg.CommandAdd {
		args = []string{"go.d:vnode", string(command), name}
	}
	return h.reply(args, payload)
}

// addJob adds the DynCfg job name and enables it; it returns the reply of
// the enable command.
func (h *gateHarness) addJob(name, payload string) (int, string) {
	h.t.Helper()
	require.Equal(h.t, 202, h.command([]string{"go.d:collector:test", "add", name}, payload))
	return h.reply([]string{"go.d:collector:test:" + name, "enable"}, "")
}

func (h *gateHarness) graphStatusOf(id string) string {
	record, ok := h.generation.vnodes.graph.Lookup(id)
	if !ok {
		return ""
	}
	return record.Status
}

func (h *gateHarness) waitGraphOf(id string, want dyncfg.Status) {
	h.t.Helper()
	require.Eventually(h.t, func() bool { return h.graphStatusOf(id) == want.String() }, 5*time.Second,
		time.Millisecond, "graph status of %s %q, want %q", id, h.graphStatusOf(id), want)
}

func (h *gateHarness) waitRegisteredNode(id, unitID, guid string) {
	h.t.Helper()
	var last string
	if !assert.Eventually(h.t, func() bool {
		unit, ok := h.consumer.registered(id)
		last = fmt.Sprintf("%v %s %s", ok, unit.ID, uuid.UUID(unit.NodeID))
		return ok && unit.ID == unitID && uuid.UUID(unit.NodeID).String() == guid
	}, 5*time.Second, time.Millisecond, "registration of %s", id) {
		claim, _ := h.generation.dyncfg.OwnershipClaim(id)
		h.t.Fatalf("registration of %s: %s; claim %+v; graph %s", id, last, claim, h.graphStatusOf(id))
	}
}

func TestOwnershipNodeVnodeEditRebuildsInstalledJob(t *testing.T) {
	h := newGateHarness(t)
	code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, ""))
	require.Equal(t, 202, code)
	h.addJob("job", `{"update_every":1,"vnode":"db"}`)
	h.waitGraph(dyncfg.StatusRunning)
	h.noMoreProbes(1, 1)

	// Sharing the vnode stops the installed job and rebuilds it in standby.
	code, _ = h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDA, `{"name":"`+gateUnitName+`"}`))
	require.Equal(t, 202, code)
	h.standby()
	h.waitRegisteredNode(gateJobID, gateUnitID, nodeGUIDA)
	h.noMoreProbes(1, 1)

	h.consumer.grant(gateUnitID)
	h.running()
	h.noMoreProbes(2, 2)

	// Unsharing it rebuilds the job without a registration.
	code, _ = h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDA, ""))
	require.Equal(t, 202, code)
	require.Eventually(t, func() bool { _, ok := h.consumer.registered(gateJobID); return !ok }, 5*time.Second,
		time.Millisecond, "the unshared job keeps its registration")
	require.Eventually(t, func() bool { return h.probe.inits.Load() == 3 }, 5*time.Second, time.Millisecond)
	h.waitGraph(dyncfg.StatusRunning)
}

func TestOwnershipNodeVnodeEditRebuildsStandbyJob(t *testing.T) {
	h := newGateHarness(t)
	shared := `{"name":"` + gateUnitName + `"}`
	code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, shared))
	require.Equal(t, 202, code)
	h.addJob("job", `{"update_every":1,"vnode":"db"}`)
	h.standby()
	h.waitRegisteredNode(gateJobID, gateUnitID, nodeGUIDA)

	// A GUID edit wakes the standby job, which registers the new node.
	code, _ = h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDB, shared))
	require.Equal(t, 202, code)
	h.waitRegisteredNode(gateJobID, gateUnitID, nodeGUIDB)
	h.standby()
	h.noMoreProbes(0, 0)
}

func TestOwnershipNodeVnodeEditDuringBuild(t *testing.T) {
	h := newGateHarness(t)
	code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, ""))
	require.Equal(t, 202, code)
	entered, release := h.probe.holdInit()
	defer release()
	require.Equal(t, 202, h.command([]string{"go.d:collector:test", "add", "job"}, `{"update_every":1,"vnode":"db"}`))
	h.submit([]string{gateExternal, "enable"}, "")
	gateReached(t, entered)

	// The vnode becomes shared while the unshared build runs Init: the build
	// is not installed, and the job rebuilds in standby.
	code, _ = h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDA, `{"name":"`+gateUnitName+`"}`))
	require.Equal(t, 202, code)
	release()
	h.standby()
	h.waitRegisteredNode(gateJobID, gateUnitID, nodeGUIDA)
	require.NotContains(t, h.statusFrames(), dyncfg.StatusRunning.String())
	require.False(t, h.consumer.isCollecting(gateJobID))
}

func TestOwnershipNodeVnodeEditDuringFailingBuild(t *testing.T) {
	h := newGateHarness(t)
	code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, `{"name":"`+gateUnitName+`"}`))
	require.Equal(t, 202, code)
	h.consumer.grant(gateUnitID)
	entered, release := h.probe.holdInit()
	defer release()
	payload := `{"update_every":1,"vnode":"db","autodetection_retry":1,"option_str":"` + unreachableOption + `"}`
	require.Equal(t, 202, h.command([]string{"go.d:collector:test", "add", "job"}, payload))
	h.submit([]string{gateExternal, "enable"}, "")
	gateReached(t, entered)

	// The vnode stops being shared while the shared build runs Init, and the
	// build then fails its Check. The failure would keep the unit of the old
	// vnode registered until the automatic retry; instead the job builds
	// again at once and fails under the unshared vnode, with no registration.
	code, _ = h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDA, ""))
	require.Equal(t, 202, code)
	release()
	require.Eventually(t, func() bool { return h.probe.inits.Load() == 2 }, 5*time.Second, time.Millisecond,
		"the failure of the build with the old vnode was committed")
	h.waitGraph(dyncfg.StatusFailed)
	require.Eventually(t, func() bool { _, ok := h.consumer.registered(gateJobID); return !ok }, 5*time.Second,
		time.Millisecond, "the failed job keeps the unit of the old vnode")
	h.waitNodeHeld(gateJobID, true)
	h.claimsAgree()
}

func TestOwnershipNodeVnodeEditWhilePredecessorStops(t *testing.T) {
	h := newGateHarness(t)
	code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, ""))
	require.Equal(t, 202, code)
	h.addJob("job", `{"update_every":1,"vnode":"db"}`)
	h.waitGraph(dyncfg.StatusRunning)

	// An update hands its checked build to activation, which waits until the
	// old runtime stops. The vnode becomes shared meanwhile: the build is
	// outdated, and the job rebuilds in standby without another vnode edit.
	entered, release := h.probe.holdCleanup()
	defer release()
	require.Equal(t, 202, h.command([]string{gateExternal, "update"}, `{"update_every":2,"vnode":"db"}`))
	gateReached(t, entered)
	code, _ = h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDA, `{"name":"`+gateUnitName+`"}`))
	require.Equal(t, 202, code)
	release()
	h.standby()
	h.waitRegisteredNode(gateJobID, gateUnitID, nodeGUIDA)
	require.False(t, h.consumer.isCollecting(gateJobID))
}

func TestOwnershipNodeVnodeGUIDEditDuringStandbyBuild(t *testing.T) {
	h := newGateHarness(t)
	shared := `{"name":"` + gateUnitName + `"}`
	code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, shared))
	require.Equal(t, 202, code)
	require.Equal(t, 202, h.command([]string{"go.d:collector:test", "add", "job"}, `{"update_every":1,"vnode":"db"}`))
	entered, release := h.probe.holdCreate()
	defer release()
	h.submit([]string{gateExternal, "enable"}, "")
	gateReached(t, entered)

	// The vnode GUID changes while the shared build constructs the job: the
	// build's standby wait is not committed with the old node, and the job
	// rebuilds and waits under the new one.
	code, _ = h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDB, shared))
	require.Equal(t, 202, code)
	release()
	h.waitRegisteredNode(gateJobID, gateUnitID, nodeGUIDB)
	h.standby()
	require.Equal(t, 1, h.consumer.setCount(), "the old node was registered")
	require.NotContains(t, h.statusFrames(), dyncfg.StatusFailed.String())
}

func TestOwnershipNodeUnsharedVnodeEditKeepsJob(t *testing.T) {
	// Master alone: a vnode without ha keeps the live GUID path; its jobs
	// are not rebuilt and make no consumer call.
	h := newGateHarness(t)
	code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, ""))
	require.Equal(t, 202, code)
	h.addJob("job", `{"update_every":1,"vnode":"db"}`)
	h.waitGraph(dyncfg.StatusRunning)
	code, _ = h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDB, ""))
	require.Equal(t, 202, code)
	require.Never(t, func() bool { return h.probe.inits.Load() != 1 || h.graphStatus() != "running" },
		300*time.Millisecond, 10*time.Millisecond, "an unshared vnode edit rebuilt the job")
	require.Zero(t, h.consumer.setCount())
}

func TestOwnershipNodeRuleRejectsInteractiveJob(t *testing.T) {
	h := newGateHarness(t)
	guid := nodeGUIDA
	h.probe.nodeGUID.Store(&guid)
	code, _ := h.addJob("a", `{"update_every":1,"ha":{"name":"unit-a"}}`)
	require.Equal(t, 202, code)
	h.waitGraphOf("test_a", dyncfg.StatusAccepted)
	h.waitRegisteredNode("test_a", "manual:unit-a", nodeGUIDA)

	// Another unit on the same declared node is not admitted: enable accepts
	// before activation, so the job waits accepted with no registration, and
	// an update, which is checked before it commits, is refused.
	code, _ = h.addJob("b", `{"update_every":1,"ha":{"name":"unit-b"}}`)
	require.Equal(t, 202, code)
	h.waitGraphOf("test_b", dyncfg.StatusAccepted)
	code, body := h.reply([]string{"go.d:collector:test:b", "update"}, `{"update_every":2,"ha":{"name":"unit-b"}}`)
	require.Equal(t, 400, code)
	require.Contains(t, body, "test:a")
	_, registered := h.consumer.registered("test_b")
	require.False(t, registered)
	require.Equal(t, int64(0), h.probe.inits.Load(), "units that are not collected run no Init")

	// The same unit on the same node is admitted.
	code, _ = h.addJob("c", `{"update_every":1,"ha":{"name":"unit-a"}}`)
	require.Equal(t, 202, code)
	h.waitRegisteredNode("test_c", "manual:unit-a", nodeGUIDA)
}

// A configuration the collector refuses to share fails an UPDATE of a
// running job before it commits; the running job keeps collecting.
func TestOwnershipConfigRejectionRefusesUpdate(t *testing.T) {
	h := newGateHarness(t)
	guid := nodeGUIDA
	h.probe.nodeGUID.Store(&guid)
	h.addShared("")
	h.consumer.grant(gateUnitID)
	h.running()

	code, body := h.reply(
		[]string{gateExternal, "update"},
		`{"update_every":1,"option_str":"`+rejectedSharedOption+`","ha":{"name":"`+gateUnitName+`"}}`,
	)

	require.Equal(t, 400, code)
	require.Contains(t, body, "high availability: option_str cannot be shared")
	h.running()
	h.noMoreProbes(1, 1)
}

// A configuration the collector refuses to share is accepted by ADD and
// ENABLE, which do not resolve the unit, and fails when the job activates.
func TestOwnershipConfigRejectionFailsEnabledJob(t *testing.T) {
	h := newGateHarness(t)
	guid := nodeGUIDA
	h.probe.nodeGUID.Store(&guid)

	code, _ := h.addJob("b", `{"update_every":1,"option_str":"`+rejectedSharedOption+`","ha":{"name":"unit-b"}}`)

	require.Equal(t, 202, code)
	h.waitGraphOf("test_b", dyncfg.StatusFailed)
	_, registered := h.consumer.registered("test_b")
	require.False(t, registered)
	require.Equal(t, int64(0), h.probe.inits.Load(), "a refused configuration runs no Init")
}

func TestOwnershipNodeRuleRejectsVnodeEdit(t *testing.T) {
	h := newGateHarness(t)
	code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDB, ""))
	require.Equal(t, 202, code)
	h.addJob("job", `{"update_every":1,"vnode":"db"}`)
	h.waitGraph(dyncfg.StatusRunning)

	guid := nodeGUIDA
	h.probe.nodeGUID.Store(&guid)
	code, _ = h.addJob("a", `{"update_every":1,"ha":{"name":"unit-a"}}`)
	require.Equal(t, 202, code)
	h.waitRegisteredNode("test_a", "manual:unit-a", nodeGUIDA)

	// Moving the vnode onto the node job a writes, shared differently, is
	// refused and changes nothing.
	code, body := h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDA, ""))
	require.Equal(t, 400, code)
	require.Contains(t, body, "test:a")
	h.waitGraph(dyncfg.StatusRunning)
}

func TestOwnershipNodeRuleWaitsForDiscoveredJob(t *testing.T) {
	guid := nodeGUIDA
	configs := []confgroup.Config{
		discoveredJob("a", map[string]any{"name": "unit-a"}),
		discoveredJob("b", map[string]any{"name": "unit-b"}),
		discoveredJob("plain", nil),
	}
	h := newGateHarnessWith(t, func(p *gateProbe) { p.nodeGUID.Store(&guid) }, configs...)
	consumer := h.consumer

	// One of the two units claims the node first and waits in standby; the
	// other is refused and waits accepted. Neither unit is collected, so
	// neither runs Init. The job without ha declares the same node but is not
	// checked, and runs.
	h.waitGraphOf("test_plain", dyncfg.StatusRunning)
	var holder, waiter string
	require.Eventually(t, func() bool {
		_, a := consumer.registered("test_a")
		_, b := consumer.registered("test_b")
		switch {
		case a && !b:
			holder, waiter = "a", "b"
		case b && !a:
			holder, waiter = "b", "a"
		default:
			return false
		}
		return h.graphStatusOf("test_"+waiter) == dyncfg.StatusAccepted.String()
	}, 5*time.Second, time.Millisecond)
	require.Equal(t, int64(1), h.probe.inits.Load(), "only the job without ha runs Init")

	// Disabling the holder releases the node: the waiting job wakes and
	// claims it.
	require.Equal(t, 200, h.command([]string{"go.d:collector:test:" + holder, "disable"}, ""))
	h.waitRegisteredNode("test_"+waiter, "manual:unit-"+waiter, nodeGUIDA)
	_, registered := consumer.registered("test_" + holder)
	require.False(t, registered)
}

func discoveredJob(name string, ha map[string]any) confgroup.Config {
	config := confgroup.Config{
		"module":          "test",
		"name":            name,
		"update_every":    1,
		"__source_type__": "user",
		"__source__":      "test",
		"__provider__":    "test",
	}
	if ha != nil {
		config["ha"] = ha
	}
	return config
}

func TestOwnershipNodeVnodeGUIDEditUpdatesNodeID(t *testing.T) {
	h := newGateHarness(t)
	shared := `{"name":"` + gateUnitName + `"}`
	h.consumer.grant(gateUnitID)
	code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, shared))
	require.Equal(t, 202, code)
	h.addJob("job", `{"update_every":1,"vnode":"db"}`)
	h.running()
	h.waitRegisteredNode(gateJobID, gateUnitID, nodeGUIDA)

	// The unit keeps its manual name; the rebuilt job registers the new node.
	code, _ = h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDB, shared))
	require.Equal(t, 202, code)
	h.waitRegisteredNode(gateJobID, gateUnitID, nodeGUIDB)
	h.running()
}

func TestOwnershipNodeRuleChecksInstall(t *testing.T) {
	// A job that never waits in standby, here one of a vnode without ha, is
	// checked before it installs.
	h := newGateHarness(t)
	guid := nodeGUIDA
	h.probe.nodeGUID.Store(&guid)
	h.consumer.grant("manual:unit-a")
	code, _ := h.addJob("a", `{"update_every":1,"ha":{"name":"unit-a"}}`)
	require.Equal(t, 202, code)
	h.waitGraphOf("test_a", dyncfg.StatusRunning)

	code, _ = h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, ""))
	require.Equal(t, 202, code)
	code, _ = h.addJob("job", `{"update_every":1,"vnode":"db"}`)
	require.Equal(t, 202, code)
	require.Never(t, func() bool { return h.graphStatus() == dyncfg.StatusRunning.String() }, 300*time.Millisecond,
		10*time.Millisecond, "the vnode job installed on a node a shared job holds")
	h.waitGraph(dyncfg.StatusAccepted)

	// Disabling the shared job releases the node: the vnode job installs.
	require.Equal(t, 200, h.command([]string{"go.d:collector:test:a", "disable"}, ""))
	h.waitGraph(dyncfg.StatusRunning)
}

func TestOwnershipNodeRuleFollowsUnsharedVnodeGUIDEdit(t *testing.T) {
	// A vnode without ha keeps the live path through a GUID edit; its job
	// writes the new node from then on and keeps it.
	h := newGateHarness(t)
	code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, ""))
	require.Equal(t, 202, code)
	h.addJob("job", `{"update_every":1,"vnode":"db"}`)
	h.waitGraph(dyncfg.StatusRunning)
	code, _ = h.vnodeCommand("db", dyncfg.CommandUpdate, vnodePayload(nodeGUIDB, ""))
	require.Equal(t, 202, code)

	guid := nodeGUIDB
	h.probe.nodeGUID.Store(&guid)
	h.consumer.grant("manual:unit-a")
	code, _ = h.addJob("a", `{"update_every":1,"ha":{"name":"unit-a"}}`)
	require.Equal(t, 202, code)
	require.Never(t, func() bool { return h.graphStatusOf("test_a") == dyncfg.StatusRunning.String() },
		300*time.Millisecond, 10*time.Millisecond, "a shared job installed on the node of the vnode job")
	h.waitGraphOf("test_a", dyncfg.StatusAccepted)
	h.waitGraph(dyncfg.StatusRunning)
}

// waitNodeHeld waits until the node index holds a node for the job, or holds
// none.
func (h *gateHarness) waitNodeHeld(id string, held bool) {
	h.t.Helper()
	require.Eventually(h.t, func() bool { return h.generation.dyncfg.NodeHeld(id) == held }, 5*time.Second,
		time.Millisecond, "node held by %s, want %v", id, held)
}

// nodeConflicts returns the node rule warnings logged for the job.
func (h *gateHarness) nodeConflicts(id string) []string {
	var warnings []string
	for _, event := range h.diagnostic.snapshot() {
		if event.Resource == id && event.Level == jobmgr.DiagnosticWarning &&
			event.Name == "job not admitted by the high availability node rule" && event.Err != nil {
			warnings = append(warnings, event.Err.Error())
		}
	}
	return warnings
}

// waitNodeConflict waits until the job is refused by the node rule with a
// warning naming the job other.
func (h *gateHarness) waitNodeConflict(id, other string) {
	h.t.Helper()
	require.Eventually(h.t, func() bool {
		return slices.ContainsFunc(h.nodeConflicts(id), func(warning string) bool {
			return strings.Contains(warning, "job '"+other+"'")
		})
	}, 5*time.Second, time.Millisecond, "node rule warnings of %s: %q", id, h.nodeConflicts(id))
}

// retry runs the scheduler until the job's Check ran again.
func (h *gateHarness) retry() {
	h.t.Helper()
	checks := h.probe.checks.Load()
	require.Eventually(h.t, func() bool {
		h.tick(1)
		return h.probe.checks.Load() > checks
	}, 10*time.Second, time.Millisecond, "the job was not retried")
}

// A Passive re-add turns the claim dormant: the job no longer holds its node.
// The ENABLE build passes the node rule and holds it again.
func TestOwnershipNodeClaimPassiveAddFreesNode(t *testing.T) {
	h := newGateHarness(t)
	guid := nodeGUIDA
	h.probe.nodeGUID.Store(&guid)
	h.addShared("")
	h.consumer.grant(gateUnitID)
	h.running()
	h.waitNodeHeld(gateJobID, true)

	require.Equal(t, 202, h.command([]string{"go.d:collector:test", "add", "job"},
		`{"update_every":1,"ha":{"name":"`+gateUnitName+`"}}`))
	h.waitGraph(dyncfg.StatusAccepted)
	h.waitNodeHeld(gateJobID, false)
	_, registered := h.consumer.registered(gateJobID)
	require.True(t, registered, "the dormant claim keeps the unit")

	require.Equal(t, 202, h.command([]string{gateExternal, "enable"}, ""))
	h.running()
	h.waitNodeHeld(gateJobID, true)
	h.claimsAgree()
}

// A changed configuration that waits before its build resolves anything
// leaves a dormant claim, which holds no node: another job takes the node,
// and the changed job, once built, waits on it.
func TestOwnershipNodeClaimChangedConfigurationFreesNode(t *testing.T) {
	h := newGateHarness(t)
	guid := nodeGUIDA
	h.probe.nodeGUID.Store(&guid)
	h.addShared("")
	h.consumer.grant(gateUnitID)
	h.running()
	h.waitNodeHeld(gateJobID, true)

	// A re-add with another configuration, enabled while its vnode does not
	// exist: the job waits on the vnode with nothing built.
	require.Equal(t, 202, h.command([]string{"go.d:collector:test", "add", "job"}, `{"update_every":1,"vnode":"db"}`))
	h.waitGraph(dyncfg.StatusAccepted)
	require.Equal(t, 202, h.command([]string{gateExternal, "enable"}, ""))
	h.waitGraph(dyncfg.StatusAccepted)
	require.True(t, h.generation.dyncfg.ActivationEnabled(gateJobID))
	h.waitNodeHeld(gateJobID, false)

	h.consumer.grant("manual:unit-b")
	code, _ := h.addJob("b", `{"update_every":1,"ha":{"name":"unit-b"}}`)
	require.Equal(t, 202, code)
	h.waitGraphOf("test_b", dyncfg.StatusRunning)
	h.waitNodeHeld("test_b", true)

	// The vnode writes the node job b holds, without ha: the job is refused.
	code, _ = h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, ""))
	require.Equal(t, 202, code)
	h.waitNodeConflict(gateJobID, "test:b")
	h.waitGraph(dyncfg.StatusAccepted)
	require.False(t, h.generation.dyncfg.NodeHeld(gateJobID))
	h.waitGraphOf("test_b", dyncfg.StatusRunning)
	h.claimsAgree()
}

// The node-only claim of an unshared vnode job is never dormant: where a unit
// claim would turn dormant, it ends, and it never reaches the gate.
func TestOwnershipNodeOnlyClaimEndsWhenPassive(t *testing.T) {
	h := newGateHarness(t)
	code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, ""))
	require.Equal(t, 202, code)
	code, _ = h.addJob("job", `{"update_every":1,"vnode":"db"}`)
	require.Equal(t, 202, code)
	h.waitGraph(dyncfg.StatusRunning)
	h.waitNodeHeld(gateJobID, true)
	claim, _ := h.generation.dyncfg.OwnershipClaim(gateJobID)
	require.True(t, claim.HoldsNode())
	require.False(t, claim.HoldsUnit())

	require.Equal(t, 202, h.command([]string{"go.d:collector:test", "add", "job"}, `{"update_every":1,"vnode":"db"}`))
	h.waitGraph(dyncfg.StatusAccepted)
	h.waitNodeHeld(gateJobID, false)
	claim, _ = h.generation.dyncfg.OwnershipClaim(gateJobID)
	require.Nil(t, claim)
	require.Zero(t, h.consumer.setCount(), "an unshared job reached the gate")
	h.claimsAgree()
}

// A shared job in automatic retry whose failed builds resolve its node keeps
// it: a job that conflicts with it keeps waiting.
func TestOwnershipNodeClaimRetryKeepsNode(t *testing.T) {
	h := newGateHarness(t)
	guid := nodeGUIDA
	h.probe.nodeGUID.Store(&guid)
	h.addShared(`,"autodetection_retry":1,"option_str":"` + unreachableOption + `"`)
	h.consumer.grant(gateUnitID)
	h.waitGraph(dyncfg.StatusFailed)
	h.waitNodeHeld(gateJobID, true)

	code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, ""))
	require.Equal(t, 202, code)
	code, _ = h.addJob("v", `{"update_every":1,"vnode":"db"}`)
	require.Equal(t, 202, code)
	h.waitNodeConflict("test_v", "test:job")

	h.retry()
	h.retry()
	h.waitGraph(dyncfg.StatusFailed)
	require.True(t, h.generation.dyncfg.NodeHeld(gateJobID))
	require.Never(t, func() bool { return h.graphStatusOf("test_v") == dyncfg.StatusRunning.String() },
		200*time.Millisecond, 10*time.Millisecond, "the vnode job installed on the node of the job in retry")
	h.waitGraphOf("test_v", dyncfg.StatusAccepted)
	h.claimsAgree()
}

// A failed build that resolves another node never passed the node rule for
// it: the claim holds no node, and the node it held becomes free.
func TestOwnershipNodeClaimFailedBuildOnAnotherNodeFreesNode(t *testing.T) {
	h := newGateHarness(t)
	guid := nodeGUIDA
	h.probe.nodeGUID.Store(&guid)
	h.addShared(`,"autodetection_retry":1,"option_str":"` + unreachableOption + `"`)
	h.consumer.grant(gateUnitID)
	h.waitGraph(dyncfg.StatusFailed)
	h.waitNodeHeld(gateJobID, true)

	code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, vnodePayload(nodeGUIDA, ""))
	require.Equal(t, 202, code)
	code, _ = h.addJob("v", `{"update_every":1,"vnode":"db"}`)
	require.Equal(t, 202, code)
	h.waitNodeConflict("test_v", "test:job")

	other := nodeGUIDB
	h.probe.nodeGUID.Store(&other)
	h.retry()
	h.waitNodeHeld(gateJobID, false)
	h.waitGraphOf("test_v", dyncfg.StatusRunning)
	h.waitRegisteredNode(gateJobID, gateUnitID, nodeGUIDB)
	h.claimsAgree()
}
