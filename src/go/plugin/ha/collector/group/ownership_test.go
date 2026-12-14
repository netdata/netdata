// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/netipcenv"
	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/ownersvc"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

const testAuthToken = 0x5eed

// ownershipWait bounds a consumer's reaction to a decision: one renewal, the provider's reply and slack.
const ownershipWait = ownership.DefaultRenew + 2*testSlack

// withOwnership gives every member of the cluster its own ownership service on its own endpoint, as each member is a
// separate Agent, and serves it until the member's coordinator stops or the test ends. It returns each member's run
// directory.
func withOwnership(t *testing.T, tc *testCluster) map[string]string {
	t.Helper()
	runDirs := make(map[string]string)
	tc.services = make(map[string]func())
	for _, id := range tc.ids {
		runDirs[id] = shortRunDir(t)
		tc.serveOwnership(id, runDirs[id])
	}
	return runDirs
}

// serveOwnership starts a new ownership service for the member on runDir, as a new coordinator process does.
func (tc *testCluster) serveOwnership(id, runDir string) {
	svc := ownersvc.New(ownersvc.Endpoint{RunDir: runDir, AuthToken: testAuthToken}, mutedLogger())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { svc.Run(ctx); close(done) }()
	var once sync.Once
	stop := func() { once.Do(func() { cancel(); <-done }) }
	tc.t.Cleanup(stop)
	tc.services[id] = stop
	tp := tc.procs[id]
	tp.Ownership = svc
	tc.procs[id] = tp
}

// stopCoordinator stops the member's coordinator process: its group first, then its endpoint. Its plugins keep
// running.
func (tc *testCluster) stopCoordinator(id string) {
	tc.stop(id)
	tc.services[id]()
}

// startCoordinator starts the member's coordinator process again: a new ownership service on the same run directory
// and a group runtime with nothing carried over.
func (tc *testCluster) startCoordinator(id, runDir string) {
	tc.serveOwnership(id, runDir)
	tp := tc.procs[id]
	tp.proc = newProcess()
	tc.procs[id] = tp
	tc.start(id)
}

// shortRunDir returns a run directory short enough for a Unix socket path.
func shortRunDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return t.TempDir()
	}
	dir, err := os.MkdirTemp("/tmp", "nd_ha_")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func mutedLogger() *logger.Logger {
	l := logger.New()
	l.Mute()
	return l
}

// startConsumer starts a collection plugin of member id once the member's endpoint accepts connections, as a plugin
// that starts after its coordinator. A plugin that starts earlier reaches the endpoint one renewal later.
func (tc *testCluster) startConsumer(id, runDir string, units map[string]ownership.Unit) *testConsumer {
	tc.t.Helper()
	select {
	case <-tc.procs[id].Ownership.Listening():
	case <-time.After(ownershipWait):
		tc.t.Fatalf("member %s: the ownership endpoint is not listening within %v", id, ownershipWait)
	}
	return startConsumer(tc.t, runDir, units)
}

// testConsumer is one collection plugin of a member, holding units through its member's endpoint.
type testConsumer struct {
	*ownership.Consumer
	cancel context.CancelFunc
	done   chan struct{}
}

func startConsumer(t *testing.T, runDir string, units map[string]ownership.Unit) *testConsumer {
	t.Helper()
	c, err := ownership.NewConsumer(ownership.ConsumerConfig{
		RunDir:    runDir,
		AuthToken: testAuthToken,
		Name:      "test.plugin",
		Log:       mutedLogger(),
	})
	require.NoError(t, err)
	for key, u := range units {
		c.Set(key, u)
	}
	ctx, cancel := context.WithCancel(context.Background())
	tcons := &testConsumer{Consumer: c, cancel: cancel, done: make(chan struct{})}
	go func() { c.Run(ctx); close(tcons.done) }()
	t.Cleanup(tcons.stop)
	return tcons
}

func (c *testConsumer) stop() {
	c.cancel()
	<-c.done
}

func (c *testConsumer) decision(key string) ownership.Decision {
	d, _ := c.Decision(key)
	return d
}

func unit(id string, node byte) ownership.Unit {
	u := ownership.Unit{ID: id, Group: testGroup, Module: "snmp", Job: id}
	if node != 0 {
		u.NodeID = [16]byte{node}
	}
	return u
}

var (
	ownedAnswer   = ownership.Decision{Collect: true, Answer: ownership.StatusOwned}
	standbyAnswer = ownership.Decision{Collect: false, Answer: ownership.StatusStandby}
)

// unitRows returns the member's view of the group's units.
func (tc *testCluster) unitRows(id string) []status.UnitRow {
	for _, g := range tc.procs[id].Registry.Groups() {
		return g.Units
	}
	return nil
}

func (tc *testCluster) member(id string) status.Identity {
	return tc.procs[id].Member
}

// A unit two members have is collected by exactly one of them. When that member fails, the other takes the unit
// over; when the failed member returns, the unit stays where it is.
func TestOwnershipOneOwnerFailoverNoFailback(t *testing.T) {
	ids := []string{"a", "b"}
	tc := newTestCluster(t, ids...)
	runDirs := withOwnership(t, tc)
	tc.startAll()
	consumers := map[string]*testConsumer{}
	for _, id := range ids {
		consumers[id] = tc.startConsumer(id, runDirs[id], map[string]ownership.Unit{"job": unit("manual:x", 0)})
	}
	active := tc.waitOneActive(2*testHoldDown+testSlack, ids...)
	other := tc.others(active)[0]

	tc.wait(ownershipWait, "one owner of the unit", func() bool {
		return consumers[active].decision("job") == ownedAnswer && consumers[other].decision("job") == standbyAnswer
	})
	want := []status.UnitRow{{
		ID:         "manual:x",
		Module:     "snmp",
		Job:        "manual:x",
		Owner:      tc.member(active),
		Candidates: []status.Identity{tc.member("a"), tc.member("b")},
	}}
	tc.wait(testSlack, "both members show the owner", func() bool {
		return assert.ObjectsAreEqual(want, tc.unitRows("a")) && assert.ObjectsAreEqual(want, tc.unitRows("b"))
	})

	// The owner's host fails: its plugin goes with it, and its peers stop hearing from it.
	consumers[active].stop()
	var addrs []string
	for _, id := range ids {
		addrs = append(addrs, tc.addrs[id])
	}
	tc.net.Isolate(tc.addrs[active], addrs)
	tc.wait(testFailureTimeout+testHoldDown+ownershipWait, "the other member takes the unit over", func() bool {
		return consumers[other].decision("job") == ownedAnswer
	})

	// The failed host returns with its plugin: the unit does not move back. Its coordinator restarts with a new
	// endpoint and carries nothing over.
	tc.net.Heal()
	tc.stopCoordinator(active)
	tc.startCoordinator(active, runDirs[active])
	consumers[active] = tc.startConsumer(active, runDirs[active], map[string]ownership.Unit{"job": unit("manual:x", 0)})
	tc.wait(testFailureTimeout+testHoldDown+ownershipWait, "the returning member stands by", func() bool {
		return consumers[active].decision("job") == standbyAnswer
	})
	for deadline := time.Now().Add(ownershipWait); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		require.Equal(t, ownedAnswer, consumers[other].decision("job"), "the unit stays with the member that took it")
		require.Equal(t, standbyAnswer, consumers[active].decision("job"))
	}
}

// A unit that two local jobs hold shows the same job on every member, whatever order each member's jobs started in.
func TestOwnershipUnitOfTwoJobs(t *testing.T) {
	ids := []string{"a", "b"}
	tc := newTestCluster(t, ids...)
	runDirs := withOwnership(t, tc)
	tc.startAll()
	active := tc.waitOneActive(2*testHoldDown+testSlack, ids...)
	job := func(name string) ownership.Unit {
		return ownership.Unit{ID: "manual:x", Group: testGroup, Module: "snmp", Job: name}
	}
	a := tc.startConsumer("a", runDirs["a"], map[string]ownership.Unit{"sw-2": job("sw-2")})
	b := tc.startConsumer("b", runDirs["b"], map[string]ownership.Unit{"sw-1": job("sw-1")})

	want := []status.UnitRow{{
		ID:         "manual:x",
		Module:     "snmp",
		Job:        "sw-1",
		Owner:      tc.member(active),
		Candidates: []status.Identity{tc.member("a"), tc.member("b")},
	}}
	// Force the first labels to reach the view before the second jobs join.
	// The next renewal on a changes only its local job label.
	first := want[0]
	first.Job = "sw-2"
	tc.wait(ownershipWait, "both members show their initial job", func() bool {
		return assert.ObjectsAreEqual([]status.UnitRow{first}, tc.unitRows("a")) && assert.ObjectsAreEqual(want, tc.unitRows("b"))
	})
	a.Set("sw-1", job("sw-1"))
	b.Set("sw-2", job("sw-2"))
	tc.wait(ownershipWait, "both members show the first job", func() bool {
		return assert.ObjectsAreEqual(want, tc.unitRows("a")) && assert.ObjectsAreEqual(want, tc.unitRows("b"))
	})
}

// A unit only one member has is collected there, whichever member is active, and every member shows it with a
// single candidate.
func TestOwnershipSingleCandidate(t *testing.T) {
	ids := []string{"a", "b"}
	tc := newTestCluster(t, ids...)
	runDirs := withOwnership(t, tc)
	tc.startAll()
	tc.waitOneActive(2*testHoldDown+testSlack, ids...)
	only := tc.startConsumer("b", runDirs["b"], map[string]ownership.Unit{"job": unit("manual:y", 0)})

	tc.wait(ownershipWait, "the only candidate owns the unit", func() bool {
		return only.decision("job") == ownedAnswer
	})
	// Only the member whose consumer holds the unit knows its job.
	onPeer := []status.UnitRow{{
		ID:         "manual:y",
		Owner:      tc.member("b"),
		Candidates: []status.Identity{tc.member("b")},
	}}
	onOwner := []status.UnitRow{{
		ID:         "manual:y",
		Module:     "snmp",
		Job:        "manual:y",
		Owner:      tc.member("b"),
		Candidates: []status.Identity{tc.member("b")},
	}}
	tc.wait(testSlack, "both members show one candidate", func() bool {
		return assert.ObjectsAreEqual(onPeer, tc.unitRows("a")) && assert.ObjectsAreEqual(onOwner, tc.unitRows("b"))
	})
	for _, id := range ids {
		got, err := collectSeries(tc, id)
		require.NoError(t, err)
		assert.Equal(t, 1.0, float64(got["units_single_candidate"]), id)
		assert.Equal(t, 1.0, float64(got["units_owned_here"]+got["units_owned_elsewhere"]), id)
	}
}

// Two units that report into one node, on different members, are flagged on every member.
func TestOwnershipSharedNode(t *testing.T) {
	ids := []string{"a", "b"}
	tc := newTestCluster(t, ids...)
	runDirs := withOwnership(t, tc)
	tc.startAll()
	tc.waitOneActive(2*testHoldDown+testSlack, ids...)
	tc.startConsumer("a", runDirs["a"], map[string]ownership.Unit{"job": unit("manual:core-a", 9)})
	tc.startConsumer("b", runDirs["b"], map[string]ownership.Unit{
		"job":   unit("manual:core-b", 9),
		"other": unit("manual:edge", 8),
	})

	for _, id := range ids {
		tc.wait(ownershipWait, fmt.Sprintf("member %s flags the shared node", id), func() bool {
			got, err := collectSeries(tc, id)
			return err == nil && got["units_shared_node"] == 2
		})
	}
}

// When the coordinator stops, its plugins keep collecting what they collected and keep standing by where they stood
// by.
func TestOwnershipCoordinatorStopKeepsConsumers(t *testing.T) {
	ids := []string{"a", "b"}
	tc := newTestCluster(t, ids...)
	runDirs := withOwnership(t, tc)
	tc.startAll()
	consumers := map[string]*testConsumer{}
	for _, id := range ids {
		consumers[id] = tc.startConsumer(id, runDirs[id], map[string]ownership.Unit{"job": unit("manual:x", 0)})
	}
	active := tc.waitOneActive(2*testHoldDown+testSlack, ids...)
	other := tc.others(active)[0]
	tc.wait(ownershipWait, "one owner of the unit", func() bool {
		return consumers[active].decision("job") == ownedAnswer && consumers[other].decision("job") == standbyAnswer
	})

	for _, id := range ids {
		tc.stopCoordinator(id)
	}
	for deadline := time.Now().Add(2 * ownershipWait); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		require.True(t, consumers[active].decision("job").Collect, "the owner's plugin keeps collecting")
		require.False(t, consumers[other].decision("job").Collect, "the other plugin keeps standing by")
	}
}

// A quick restart of the active member's coordinator stops nothing: while no active member is visible, every unit
// is answered PENDING, so the plugin that collected keeps collecting, the one that stood by keeps standing by, and a
// unit added meanwhile is not collected. The restarted member, ranking first, takes the active role back after its
// hold-down and owns the unit again.
func TestOwnershipQuickCoordinatorRestart(t *testing.T) {
	ids := []string{"a", "b"}
	tc := newTestCluster(t, ids...)
	// A hold-down well above the restart time, so the peer cannot take over meanwhile.
	tc.holdDown = 5 * time.Second
	runDirs := withOwnership(t, tc)
	tc.startAll()
	consumers := map[string]*testConsumer{}
	for _, id := range ids {
		consumers[id] = tc.startConsumer(id, runDirs[id], map[string]ownership.Unit{"job": unit("manual:x", 0)})
	}
	active := tc.waitOneActive(2*tc.holdDown+testSlack, ids...)
	other := tc.others(active)[0]
	tc.wait(ownershipWait, "one owner of the unit", func() bool {
		return consumers[active].decision("job") == ownedAnswer && consumers[other].decision("job") == standbyAnswer
	})

	tc.stopCoordinator(active)
	tc.startCoordinator(active, runDirs[active])
	consumers[active].Set("new", unit("manual:new", 0))

	// Until the restarted member is active again, nothing starts or stops.
	deadline := time.Now().Add(2*tc.holdDown + testSlack)
	for {
		kept := consumers[active].decision("job")
		added := consumers[active].decision("new")
		stood := consumers[other].decision("job")
		if m, ok := tc.local(active); ok && m.Role == status.RoleActive {
			break
		}
		require.True(t, kept.Collect, "the owner's plugin keeps collecting: %+v", kept)
		require.False(t, added.Collect, "a unit added meanwhile is not collected: %+v", added)
		require.False(t, stood.Collect, "the other plugin keeps standing by: %+v", stood)
		require.False(t, time.Now().After(deadline), "the restarted member did not take the active role back")
		time.Sleep(20 * time.Millisecond)
	}
	assert.Equal(t, active, tc.waitOneActive(testSlack, ids...))
	tc.wait(ownershipWait, "the restarted member owns its units", func() bool {
		return consumers[active].decision("job") == ownedAnswer && consumers[active].decision("new") == ownedAnswer &&
			consumers[other].decision("job") == standbyAnswer
	})
}

// A coordinator that restarts after a peer took over finds the peer active: its plugin, which kept collecting while
// it had no provider, stands by as soon as the restarted member sees the active peer.
func TestOwnershipCoordinatorRestartAfterTakeover(t *testing.T) {
	ids := []string{"a", "b"}
	tc := newTestCluster(t, ids...)
	runDirs := withOwnership(t, tc)
	tc.startAll()
	consumers := map[string]*testConsumer{}
	for _, id := range ids {
		consumers[id] = tc.startConsumer(id, runDirs[id], map[string]ownership.Unit{"job": unit("manual:x", 0)})
	}
	active := tc.waitOneActive(2*testHoldDown+testSlack, ids...)
	other := tc.others(active)[0]
	tc.wait(ownershipWait, "one owner of the unit", func() bool {
		return consumers[active].decision("job") == ownedAnswer && consumers[other].decision("job") == standbyAnswer
	})

	tc.stopCoordinator(active)
	tc.waitOneActive(testHoldDown+testSlack, other)
	tc.wait(ownershipWait, "the peer takes the unit over", func() bool {
		return consumers[other].decision("job") == ownedAnswer
	})
	require.True(t, consumers[active].decision("job").Collect, "without a provider the plugin keeps its last state")

	tc.startCoordinator(active, runDirs[active])
	tc.wait(testFailureTimeout+ownershipWait, "the restarted member's plugin stands by", func() bool {
		return consumers[active].decision("job") == standbyAnswer
	})
	assert.Equal(t, other, tc.waitOneActive(testSlack, ids...))
	assert.Equal(t, ownedAnswer, consumers[other].decision("job"))
}

// consumerChildEnv makes the test binary act as the collection plugin of TestOwnershipAcrossProcesses.
const consumerChildEnv = "HA_TEST_OWNERSHIP_CONSUMER"

// A collection plugin in another process reaches the coordinator through the endpoint that both derive from the
// Agent's environment (NETDATA_RUN_DIR verbatim and NETDATA_INVOCATION_ID), and collects the unit its member owns.
// A NETDATA_RUN_DIR set for the test is used as given, so a run can check a particular directory string, such as
// the Windows Agent's.
func TestOwnershipAcrossProcesses(t *testing.T) {
	if os.Getenv(consumerChildEnv) == "1" {
		runConsumerChild(t)
		return
	}
	if os.Getenv("NETDATA_RUN_DIR") == "" {
		t.Setenv("NETDATA_RUN_DIR", shortRunDir(t))
	}
	t.Setenv("NETDATA_INVOCATION_ID", "6f1c2a4e-9b3d-4c5e-8f70-a1b2c3d4e5f6")
	token, err := netipcenv.AuthToken()
	require.NoError(t, err)

	tp := testProc(t)
	tp.Ownership = ownersvc.New(ownersvc.Endpoint{RunDir: netipcenv.RunDir(), AuthToken: token}, mutedLogger())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { tp.Ownership.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	_, err = startGroup(t, newGroup(tp, testGroup))
	require.NoError(t, err)
	select {
	case <-tp.Ownership.Listening():
	case <-time.After(5 * time.Second):
		t.Fatal("the endpoint did not open")
	}

	// The test binary by its path, however it was started: exec refuses a bare name found in the working directory.
	self, err := os.Executable()
	require.NoError(t, err)
	child, cancelChild := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelChild()
	cmd := exec.CommandContext(child, self, "-test.run=^TestOwnershipAcrossProcesses$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), consumerChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "the consumer process failed:\n%s", out)
	t.Logf("consumer process:\n%s", out)
}

func runConsumerChild(t *testing.T) {
	token, err := netipcenv.AuthToken()
	require.NoError(t, err)
	c, err := ownership.NewConsumer(ownership.ConsumerConfig{
		RunDir:    netipcenv.RunDir(),
		AuthToken: token,
		Name:      "test.plugin",
		Log:       mutedLogger(),
	})
	require.NoError(t, err)
	c.Set("job", unit("manual:x", 0))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	deadline := time.Now().Add(ownershipWait)
	for {
		d, _ := c.Decision("job")
		if d == ownedAnswer {
			t.Logf("run directory %q: the unit is owned", netipcenv.RunDir())
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("run directory %q: decision %+v, want %+v", netipcenv.RunDir(), d, ownedAnswer)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A held member's plugins stand by for every unit, a unit only it has included, and its peer takes the shared unit.
// Once resumed, the member collects the unit only it has and takes nothing back.
func TestOwnershipForcedStandby(t *testing.T) {
	ids := []string{"a", "b"}
	tc := newTestCluster(t, ids...)
	runDirs := withOwnership(t, tc)
	tc.startAll()
	active := tc.waitOneActive(2*testHoldDown+testSlack, ids...)
	other := tc.others(active)[0]
	mine := tc.startConsumer(active, runDirs[active], map[string]ownership.Unit{
		"shared": unit("manual:x", 0),
		"only":   unit("manual:only", 0),
	})
	tc.startConsumer(other, runDirs[other], map[string]ownership.Unit{"shared": unit("manual:x", 0)})
	tc.wait(ownershipWait, "the active member collects both units", func() bool {
		return mine.decision("shared") == ownedAnswer && mine.decision("only") == ownedAnswer
	})

	tc.control(active, status.ActionHold)
	tc.wait(ownershipWait, "the held member's plugin stands by for every unit", func() bool {
		return mine.decision("shared") == standbyAnswer && mine.decision("only") == standbyAnswer
	})
	tc.wait(testHoldDown+ownershipWait, "the peer takes the shared unit over", func() bool {
		rows := tc.unitRows(other)
		return len(rows) == 1 && rows[0].ID == "manual:x" && rows[0].Owner == tc.member(other)
	})
	// The held member counts the shared unit as owned once it has the peer's advertisement.
	tc.wait(ownershipWait, "nobody collects the unit only the held member has", func() bool {
		got, err := collectSeries(tc, active)
		return err == nil && got["units_no_owner"] == 1
	})
	got, err := collectSeries(tc, active)
	require.NoError(t, err)
	assert.Equal(t, 1.0, float64(got[`role_state{role_state="forced_standby"}`]))
	noOwnerOverdue := func() float64 {
		got, err := collectSeries(tc, active)
		if err != nil {
			return -1
		}
		return float64(got["units_no_owner_overdue"])
	}
	tc.wait(2*testHoldDown+testFailureTimeout+testSlack, "the unit counts as without an owner past an election",
		func() bool { return noOwnerOverdue() == 1 })

	tc.wait(testSlack, "the held member sees the active member", func() bool {
		return tc.roleSeenBy(active, other) == status.RoleActive
	})
	tc.control(active, status.ActionResume)
	tc.wait(ownershipWait, "the resumed member collects the unit only it has", func() bool {
		return mine.decision("only") == ownedAnswer
	})
	assert.Equal(t, 0.0, noOwnerOverdue(), "the unit has an owner again")
	for deadline := time.Now().Add(ownershipWait); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		require.Equal(t, standbyAnswer, mine.decision("shared"), "the shared unit stays with the peer")
	}
}

// A held member advertises no units, so no nodes either: it still reports a node its own units share, and its peer
// stops counting the held member's units.
func TestOwnershipForcedStandbySharedNode(t *testing.T) {
	ids := []string{"a", "b"}
	tc := newTestCluster(t, ids...)
	runDirs := withOwnership(t, tc)
	tc.startAll()
	tc.waitOneActive(2*testHoldDown+testSlack, ids...)
	tc.startConsumer("a", runDirs["a"], map[string]ownership.Unit{
		"one": unit("manual:core-a1", 9),
		"two": unit("manual:core-a2", 9),
	})
	tc.startConsumer("b", runDirs["b"], map[string]ownership.Unit{"job": unit("manual:core-b", 9)})
	sharedNode := func(id string) float64 {
		got, err := collectSeries(tc, id)
		if err != nil {
			return -1
		}
		return float64(got["units_shared_node"])
	}
	for _, id := range ids {
		tc.wait(ownershipWait, "member "+id+" flags the shared node", func() bool { return sharedNode(id) == 3 })
	}

	tc.control("a", status.ActionHold)
	tc.wait(ownershipWait, "the peer stops counting the held member's units", func() bool {
		return sharedNode("b") == 0
	})
	assert.Equal(t, 3.0, sharedNode("a"), "the held member still reports its own units")
}
