// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/hashicorp/memberlist"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer/peertest"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

const (
	testHoldDown       = 2 * time.Second
	testFailureTimeout = 2 * time.Second
	// testSlack absorbs scheduling delays of a loaded test machine and one exchange of advertisements.
	testSlack = time.Second
	testGroup = "pollers"
)

var testKey = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32))

// testCluster runs one member per simulated process over loopback, on a network that can cut members off.
type testCluster struct {
	t        *testing.T
	holdDown time.Duration
	net      *peertest.Network
	ids      []string
	addrs    map[string]string
	procs    map[string]testProcess
	running  map[string]*runningGroup
	// services stops each member's ownership service; set by withOwnership.
	services map[string]func()
}

func newTestCluster(t *testing.T, ids ...string) *testCluster {
	tc := &testCluster{
		t:        t,
		holdDown: testHoldDown,
		net:      peertest.NewNetwork(),
		ids:      ids,
		addrs:    make(map[string]string),
		procs:    make(map[string]testProcess),
		running:  make(map[string]*runningGroup),
	}
	for _, id := range ids {
		tc.addrs[id] = peertest.FreeAddr(t)
		tc.procs[id] = newTestProcess(t, id, "host-"+id)
	}
	return tc
}

func (tc *testCluster) collector(id string) *Collector {
	c := newGroup(tc.procs[id], testGroup)
	c.Listen = tc.addrs[id]
	c.Key = testKey
	c.HoldDown = confopt.Duration(tc.holdDown)
	c.FailureTimeout = confopt.Duration(testFailureTimeout)
	for _, other := range tc.ids {
		if other != id {
			c.Peers = append(c.Peers, tc.addrs[other])
		}
	}
	c.newTransport = tc.net.Transport
	return c
}

func (tc *testCluster) start(id string) {
	r, err := startGroup(tc.t, tc.collector(id))
	require.NoError(tc.t, err)
	tc.running[id] = r
}

func (tc *testCluster) startAll() {
	for _, id := range tc.ids {
		tc.start(id)
	}
}

func (tc *testCluster) stop(id string) {
	tc.running[id].stop(tc.t)
	delete(tc.running, id)
}

// local returns the member's own row, or false when its group does not run.
func (tc *testCluster) local(id string) (status.MemberRow, bool) {
	for _, g := range tc.procs[id].Registry.Groups() {
		for _, m := range g.Members {
			if m.Local {
				return m, true
			}
		}
	}
	return status.MemberRow{}, false
}

// roles returns the role of every running member.
func (tc *testCluster) roles() map[string]status.Role {
	roles := make(map[string]status.Role)
	for id := range tc.running {
		if m, ok := tc.local(id); ok {
			roles[id] = m.Role
		}
	}
	return roles
}

func (tc *testCluster) activeMembers(ids ...string) []string {
	var active []string
	for _, id := range ids {
		if m, ok := tc.local(id); ok && m.Role == status.RoleActive {
			active = append(active, id)
		}
	}
	return active
}

// waitOneActive waits until exactly one of ids is active and the others are standby, and returns it.
func (tc *testCluster) waitOneActive(within time.Duration, ids ...string) string {
	tc.t.Helper()
	var active string
	tc.wait(within, "one active member among "+fmt.Sprint(ids), func() bool {
		// One observation of every member's role, so the result never mixes two moments.
		roles := tc.roles()
		var actives []string
		for _, id := range ids {
			switch roles[id] {
			case status.RoleActive:
				actives = append(actives, id)
			case status.RoleStandby:
			default:
				return false
			}
		}
		if len(actives) != 1 {
			return false
		}
		active = actives[0]
		return true
	})
	return active
}

func (tc *testCluster) wait(within time.Duration, what string, cond func() bool) {
	tc.t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			tc.t.Fatalf("%s: not reached within %v; roles %v", what, within, tc.roles())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// watch samples the roles for d and returns every member that was active at some point.
func (tc *testCluster) watch(d time.Duration, ids ...string) []string {
	var seen []string
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		for _, id := range tc.activeMembers(ids...) {
			if !slices.Contains(seen, id) {
				seen = append(seen, id)
			}
		}
	}
	slices.Sort(seen)
	return seen
}

func (tc *testCluster) others(id string) []string {
	return slices.DeleteFunc(slices.Clone(tc.ids), func(o string) bool { return o == id })
}

// Members that start together elect one active member, and every member agrees on it.
func TestGroupElectsOneActive(t *testing.T) {
	for name, ids := range map[string][]string{
		"two":   {"a", "b"},
		"three": {"a", "b", "c"},
	} {
		t.Run(name, func(t *testing.T) {
			tc := newTestCluster(t, ids...)
			tc.startAll()
			active := tc.waitOneActive(2*testHoldDown+testSlack, ids...)
			assert.Equal(t, []string{active}, tc.watch(testHoldDown, ids...), "the active member stays")

			for _, id := range ids {
				m, _ := tc.local(id)
				assert.Equal(t, statusListening, m.Status, id)
				got, err := collectSeries(tc, id)
				require.NoError(t, err)
				assert.Equal(t, metrix.SampleValue(len(ids)), got["members_alive"], id)
				assert.Equal(t, metrix.SampleValue(1), got["active_members"], id)
			}
		})
	}
}

// An isolated active member is replaced within the failure timeout plus the hold-down; while the partition lasts
// both sides have an active member, and after the heal exactly one stays active, with no flapping.
func TestGroupFailoverAndHeal(t *testing.T) {
	ids := []string{"a", "b", "c"}
	tc := newTestCluster(t, ids...)
	tc.startAll()
	old := tc.waitOneActive(2*testHoldDown+testSlack, ids...)
	rest := tc.others(old)

	var addrs []string
	for _, id := range ids {
		addrs = append(addrs, tc.addrs[id])
	}
	tc.net.Isolate(tc.addrs[old], addrs)
	cut := time.Now()
	replacement := tc.waitOneActive(testFailureTimeout+testHoldDown+testSlack, rest...)
	t.Logf("replaced after %v (bound %v)", time.Since(cut), testFailureTimeout+testHoldDown)
	m, _ := tc.local(old)
	assert.Equal(t, status.RoleActive, m.Role, "the isolated member stays active: availability first")

	tc.net.Heal()
	survivor := tc.waitOneActive(testFailureTimeout+testSlack*2, ids...)
	assert.Equal(t, replacement, survivor, "the member that took over last ranks first")
	assert.Equal(t, []string{survivor}, tc.watch(2*testHoldDown, ids...), "no flapping after the heal")
}

// A member that stops leaves the group, so its peers take over after the hold-down alone.
func TestGroupGracefulStopHandsOver(t *testing.T) {
	ids := []string{"a", "b"}
	tc := newTestCluster(t, ids...)
	tc.startAll()
	old := tc.waitOneActive(2*testHoldDown+testSlack, ids...)
	next := tc.others(old)[0]

	tc.stop(old)
	stopped := time.Now()
	tc.waitOneActive(testHoldDown+testSlack, next)
	t.Logf("took over after %v (hold-down %v)", time.Since(stopped), testHoldDown)
	got, err := collectSeries(tc, next)
	require.NoError(t, err)
	assert.Equal(t, metrix.SampleValue(1), got["members_left"])
}

// A runtime replaced within the carry-over lifetime keeps the active role and epoch, and no peer takes over.
func TestGroupReplacementKeepsRole(t *testing.T) {
	ids := []string{"a", "b"}
	tc := newTestCluster(t, ids...)
	// The lifetime, half the hold-down, must outlast the graceful leave (up to a second) between stop and start.
	tc.holdDown = 2 * testHoldDown
	tc.startAll()
	old := tc.waitOneActive(2*tc.holdDown+testSlack, ids...)
	before, _ := tc.local(old)

	tc.stop(old)
	tc.start(old)
	after, _ := tc.local(old)
	assert.Equal(t, status.RoleActive, after.Role)
	assert.Equal(t, before.Epoch, after.Epoch)
	assert.Equal(t, before.Since, after.Since, "the replacement keeps the time it took the role")
	assert.Equal(t, []string{old}, tc.watch(tc.holdDown+testSlack, ids...), "no peer takes over")
}

// A runtime replaced after the carry-over lifetime starts pending and does not fight the member that took over.
func TestGroupExpiredReplacementDoesNotFight(t *testing.T) {
	ids := []string{"a", "b"}
	tc := newTestCluster(t, ids...)
	tc.startAll()
	old := tc.waitOneActive(2*testHoldDown+testSlack, ids...)
	next := tc.others(old)[0]

	tc.stop(old)
	tc.waitOneActive(testHoldDown+testSlack, next)
	// It starts pending (TestFromSnapshot in internal/decision), and may already show standby if it joined quickly.
	tc.start(old)
	assert.Equal(t, []string{next}, tc.watch(testHoldDown+testSlack, ids...), "it never takes the role back")
	m, _ := tc.local(old)
	assert.Equal(t, status.RoleStandby, m.Role)
}

// control sends an operator request to the member's group and fails the test when it is not applied.
func (tc *testCluster) control(id string, action status.Action) status.ControlResult {
	tc.t.Helper()
	res, err := tc.procs[id].Registry.Control(context.Background(), testGroup, action)
	require.NoError(tc.t, err)
	return res
}

func (tc *testCluster) isolate(id string) {
	var addrs []string
	for _, other := range tc.ids {
		addrs = append(addrs, tc.addrs[other])
	}
	tc.net.Isolate(tc.addrs[id], addrs)
}

// A promoted standby member takes over with a higher epoch, and the previous active member steps down.
func TestGroupTakeover(t *testing.T) {
	ids := []string{"a", "b"}
	tc := newTestCluster(t, ids...)
	tc.startAll()
	old := tc.waitOneActive(2*testHoldDown+testSlack, ids...)
	next := tc.others(old)[0]
	before, _ := tc.local(old)

	res := tc.control(next, status.ActionTakeover)
	assert.Equal(t, status.ControlResult{
		Role:    status.RoleActive,
		Epoch:   before.Epoch + 1,
		Result:  "active",
		Changed: true,
	}, res, "the reply follows the takeover")
	tc.wait(testSlack, "the promoted member is the only active one", func() bool {
		return slices.Equal(tc.activeMembers(ids...), []string{next})
	})
	assert.Equal(t, "already active", tc.control(next, status.ActionTakeover).Result)
}

// Holding the active member hands the group over after the hold-down; resuming it leaves it standby, and the member
// that took over stays active.
func TestGroupStandbyHandsOver(t *testing.T) {
	ids := []string{"a", "b"}
	tc := newTestCluster(t, ids...)
	tc.startAll()
	old := tc.waitOneActive(2*testHoldDown+testSlack, ids...)
	next := tc.others(old)[0]
	before, _ := tc.local(old)

	assert.Equal(t, status.ControlResult{
		Role:    status.RoleForcedStandby,
		Epoch:   before.Epoch,
		Result:  "forced standby",
		Changed: true,
	}, tc.control(old, status.ActionHold))
	assert.Equal(t, "already in forced standby", tc.control(old, status.ActionHold).Result)
	held := time.Now()
	tc.wait(testHoldDown+2*testSlack, "the other member takes over", func() bool {
		return slices.Equal(tc.activeMembers(ids...), []string{next})
	})
	t.Logf("took over after %v (hold-down %v)", time.Since(held), testHoldDown)
	tc.wait(testSlack, "each member sees the other's role", func() bool {
		return tc.roleSeenBy(next, old) == status.RoleForcedStandby && tc.roleSeenBy(old, next) == status.RoleActive
	})

	assert.Equal(t, "resumed: standby", tc.control(old, status.ActionResume).Result)
	assert.Equal(t, "not in forced standby", tc.control(old, status.ActionResume).Result)
	assert.Equal(t, []string{next}, tc.watch(testHoldDown+testSlack, ids...), "the resumed member takes nothing back")
	m, _ := tc.local(old)
	assert.Equal(t, status.RoleStandby, m.Role)
}

// A held standby member is never elected: when the active member fails, the other standby member takes over.
func TestGroupHeldStandbyIsNotElected(t *testing.T) {
	ids := []string{"a", "b", "c"}
	tc := newTestCluster(t, ids...)
	tc.startAll()
	old := tc.waitOneActive(2*testHoldDown+testSlack, ids...)
	rest := tc.others(old)
	held, other := rest[0], rest[1]
	tc.control(held, status.ActionHold)

	tc.isolate(old)
	cut := time.Now()
	tc.wait(testFailureTimeout+testHoldDown+2*testSlack, "the other standby member takes over", func() bool {
		return slices.Equal(tc.activeMembers(held, other), []string{other})
	})
	t.Logf("took over after %v (bound %v)", time.Since(cut), testFailureTimeout+testHoldDown)
	m, _ := tc.local(held)
	assert.Equal(t, status.RoleForcedStandby, m.Role)
}

// In a partition both sides elect an active member. Holding the member of the side that should stop leaves one
// active member, before and after the heal; once resumed, it stands by.
func TestGroupPartitionHoldOneSide(t *testing.T) {
	ids := []string{"a", "b", "c"}
	tc := newTestCluster(t, ids...)
	tc.startAll()
	old := tc.waitOneActive(2*testHoldDown+testSlack, ids...)
	rest := tc.others(old)

	tc.isolate(old)
	replacement := tc.waitOneActive(testFailureTimeout+testHoldDown+testSlack, rest...)
	assert.Equal(t, sorted([]string{old, replacement}), sorted(tc.activeMembers(ids...)), "each side has an active member")

	tc.control(old, status.ActionHold)
	assert.Equal(t, []string{replacement}, tc.activeMembers(ids...))
	tc.net.Heal()
	assert.Equal(t, []string{replacement}, tc.watch(testFailureTimeout+testSlack, ids...), "one active member")
	m, _ := tc.local(old)
	assert.Equal(t, status.RoleForcedStandby, m.Role, "the hold outlasts the heal")

	tc.wait(testSlack, "the held member sees the active member", func() bool {
		return tc.roleSeenBy(old, replacement) == status.RoleActive
	})
	assert.Equal(t, "resumed: standby", tc.control(old, status.ActionResume).Result)
	assert.Equal(t, []string{replacement}, tc.watch(testHoldDown+testSlack, ids...))
}

// roleSeenBy returns the role of target as observer's group shows it.
func (tc *testCluster) roleSeenBy(observer, target string) status.Role {
	for _, g := range tc.procs[observer].Registry.Groups() {
		for _, m := range g.Members {
			if m.ID == target {
				return m.Role
			}
		}
	}
	return ""
}

func sorted(s []string) []string {
	slices.Sort(s)
	return s
}

// A runtime that continues a pending member within the carry-over lifetime keeps the time it became pending; one that
// starts after the lifetime reports the role from its own start.
func TestGroupPendingTimeIsCarriedOnlyWithinTheLifetime(t *testing.T) {
	stopped := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	pendingSince := stopped.Add(-time.Second)
	lifetime := testHoldDown / 2
	tests := map[string]struct {
		after     time.Duration
		wantSince time.Time
	}{
		"within the lifetime": {
			after:     lifetime - time.Millisecond,
			wantSince: pendingSince,
		},
		"after the lifetime": {
			after:     time.Hour,
			wantSince: stopped.Add(time.Hour),
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			tc := newTestCluster(t, "a")
			tp := tc.procs["a"]
			core, err := decision.New(decision.Config{
				Self:     "a",
				HoldDown: testHoldDown,
			}, 0, pendingSince)
			require.NoError(t, err)
			tp.proc.carryOvers.Put(testGroup, "a", carryOver{
				snapshot:  core.Snapshot(stopped),
				role:      decision.RolePending,
				roleSince: pendingSince,
			})
			now := stopped.Add(test.after)
			c := tc.collector("a")
			c.now = func() time.Time { return now }
			r, err := startGroup(t, c)
			require.NoError(t, err)
			tc.running["a"] = r

			m, ok := tc.local("a")
			require.True(t, ok)
			assert.Equal(t, status.RolePending, m.Role)
			assert.Equal(t, test.wantSince, m.Since)
		})
	}
}

// Once a stopping runtime stops deciding, its group is withdrawn: a takeover is refused while the member still leaves.
func TestGroupStoppingRefusesTakeover(t *testing.T) {
	tc := newTestCluster(t, "a")
	c := tc.collector("a")
	shutdown, release := make(chan struct{}), make(chan struct{})
	c.newTransport = func(listen string) func() (memberlist.NodeAwareTransport, error) {
		newTransport := tc.net.Transport(listen)
		return func() (memberlist.NodeAwareTransport, error) {
			tr, err := newTransport()
			if err != nil {
				return nil, err
			}
			return &heldShutdown{NodeAwareTransport: tr, entered: shutdown, release: release}, nil
		}
	}
	r, err := startGroup(t, c)
	require.NoError(t, err)
	_, err = tc.procs["a"].Registry.Control(context.Background(), testGroup, status.ActionTakeover)
	require.NoError(t, err, "a running group accepts a takeover")

	r.cancel()
	select {
	case <-shutdown:
	case <-time.After(5 * time.Second):
		t.Fatal("the listener was not shut down")
	}
	_, err = tc.procs["a"].Registry.Control(context.Background(), testGroup, status.ActionTakeover)
	assert.ErrorIs(t, err, status.ErrNotRunning, "a stopping group refuses a takeover")
	assert.Empty(t, tc.procs["a"].Registry.Groups(), "a stopping group is not listed")
	close(release)
	r.stop(t)
}

// heldShutdown holds the transport's shutdown until released, so a test can act while the member leaves.
type heldShutdown struct {
	memberlist.NodeAwareTransport
	entered chan struct{}
	release chan struct{}
}

func (h *heldShutdown) Shutdown() error {
	close(h.entered)
	<-h.release
	return h.NodeAwareTransport.Shutdown()
}

func collectSeries(tc *testCluster, id string) (map[string]metrix.SampleValue, error) {
	return collecttest.CollectScalarSeries(tc.running[id].collector, metrix.ReadFlatten())
}

// Once the listener runs, the local member's row shows it listening, at the address its peers use rather than a
// wildcard listen address, also in a group no peer event reaches.
func TestGroupLocalRowShowsTheAdvertisedAddress(t *testing.T) {
	tc := newTestCluster(t, "a")
	loopback := tc.addrs["a"]
	_, port, err := net.SplitHostPort(loopback)
	require.NoError(t, err)
	c := tc.collector("a")
	c.Listen = net.JoinHostPort("0.0.0.0", port)
	// The transport binds the loopback address, so memberlist advertises it in place of a private address.
	c.newTransport = func(string) func() (memberlist.NodeAwareTransport, error) { return tc.net.Transport(loopback) }
	r, err := startGroup(t, c)
	require.NoError(t, err)
	tc.running["a"] = r

	m, ok := tc.local("a")
	require.True(t, ok)
	assert.Equal(t, loopback, m.Address)
	assert.Equal(t, statusListening, m.Status)
}

func TestGroupAlternatePeerAddress(t *testing.T) {
	tc := newTestCluster(t, "a", "b")
	alias := peertest.FreeAddr(t)
	tc.net.ForwardTCP(alias, tc.addrs["b"])
	tc.start("b")
	c := tc.collector("a")
	c.Peers = []string{alias}
	r, err := startGroup(t, c)
	require.NoError(t, err)
	tc.running["a"] = r

	tc.wait(2*testFailureTimeout+testSlack, "two live rows, no unmatched peer", func() bool {
		rows := tc.procs["a"].Registry.Groups()[0].Members
		return len(rows) == 2 && rows[0].Local && rows[1].ID == "b" &&
			rows[1].Address == tc.addrs["b"] && rows[1].Membership == status.MembershipAlive
	})
	got, err := collectSeries(tc, "a")
	require.NoError(t, err)
	assert.Equal(t, metrix.SampleValue(2), got["members_alive"])
	assert.Equal(t, metrix.SampleValue(0), got["members_failed"])
	assert.Equal(t, metrix.SampleValue(1), got[fmt.Sprintf(`peer_state{peer=%q,peer_state="alive"}`, alias)])
	assert.Equal(t, metrix.SampleValue(0), got[fmt.Sprintf(`peer_state{peer=%q,peer_state="failed"}`, alias)])
}
