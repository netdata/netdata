// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	stdlog "log"
	"log/slog"
	"maps"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/memberlist"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer/peertest"
)

const (
	testFailureTimeout = 1500 * time.Millisecond
	// testSlack absorbs scheduling delays of a loaded test machine on top of a protocol bound.
	testSlack = 750 * time.Millisecond
	testWait  = 10 * time.Second
	testPoll  = 10 * time.Millisecond
)

var testKey = bytes.Repeat([]byte{7}, KeySize)

func TestConfigValidate(t *testing.T) {
	valid := Config{
		Group:          "g",
		ID:             "a",
		Listen:         "127.0.0.1:7946",
		Peers:          []string{"10.0.0.2", "10.0.0.3:7000", "db.example:7946", "fe80::1", "[fe80::2]:7000"},
		Key:            testKey,
		FailureTimeout: time.Second,
	}
	tests := map[string]struct {
		change  func(*Config)
		wantErr bool
	}{
		"valid":                         {change: func(*Config) {}},
		"advertise":                     {change: func(c *Config) { c.Advertise = "10.0.0.1:7946" }},
		"empty ID":                      {change: func(c *Config) { c.ID = "" }, wantErr: true},
		"listen without port":           {change: func(c *Config) { c.Listen = "127.0.0.1" }, wantErr: true},
		"listen host name":              {change: func(c *Config) { c.Listen = "localhost:7946" }, wantErr: true},
		"listen port zero":              {change: func(c *Config) { c.Listen = "127.0.0.1:0" }, wantErr: true},
		"listen port with leading zero": {change: func(c *Config) { c.Listen = "127.0.0.1:07946" }, wantErr: true},
		"listen port with sign":         {change: func(c *Config) { c.Listen = "127.0.0.1:+7946" }, wantErr: true},
		"peer port with leading zero":   {change: func(c *Config) { c.Peers = []string{"10.0.0.2:07000"} }, wantErr: true},
		"advertise host name":           {change: func(c *Config) { c.Advertise = "host:7946" }, wantErr: true},
		"peer with bad port":            {change: func(c *Config) { c.Peers = []string{"10.0.0.2:x"} }, wantErr: true},
		"empty peer":                    {change: func(c *Config) { c.Peers = []string{""} }, wantErr: true},
		"short key":                     {change: func(c *Config) { c.Key = testKey[:16] }, wantErr: true},
		"no failure timeout":            {change: func(c *Config) { c.FailureTimeout = 0 }, wantErr: true},
		"group name too long for label": {change: func(c *Config) { c.Group = string(bytes.Repeat([]byte{'g'}, 250)) }, wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := valid
			cfg.Peers = append([]string(nil), valid.Peers...)
			tc.change(&cfg)
			if tc.wantErr {
				assert.Error(t, cfg.Validate())
			} else {
				assert.NoError(t, cfg.Validate())
			}
		})
	}
}

func TestProbeIntervalBoundsFailureDetection(t *testing.T) {
	for _, size := range []int{2, 3, 4, 9, 10, 50} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			cfg := Config{
				Peers:          make([]string, size-1),
				FailureTimeout: 5 * time.Second,
			}
			n := float64(size)
			probe := cfg.ProbeInterval()
			// Worst case for one member: wait for the next probe, the probe itself, then the suspicion.
			suspicion := time.Duration(suspicionMult * max(1, math.Log10(n)) * float64(probe))
			worst := time.Duration(probeWait(size))*probe + probe + suspicion
			assert.LessOrEqual(t, worst, cfg.FailureTimeout)
			assert.Greater(t, worst, cfg.FailureTimeout*9/10)
		})
	}
}

// The gap between two probes of one member, in a running memberlist with this package's configuration, stays within
// probeWait, which the probe interval is derived from.
func TestProbeWaitBoundsTheProbeGap(t *testing.T) {
	const intervals = 24
	for _, size := range []int{2, 3, 4} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			network := peertest.NewNetwork()
			addrs := make([]string, size)
			for i := range addrs {
				addrs[i] = peertest.FreeAddr(t)
			}
			var probe time.Duration
			recorders := make([]*probeRecorder, size)
			lists := make([]*memberlist.Memberlist, size)
			for i := range addrs {
				cfg := Config{
					Group:          "g",
					ID:             strconv.Itoa(i),
					Name:           "host-" + strconv.Itoa(i),
					Listen:         addrs[i],
					Peers:          slices.Delete(slices.Clone(addrs), i, i+1),
					Key:            testKey,
					FailureTimeout: testFailureTimeout,
					NewTransport:   network.Transport(addrs[i]),
				}
				probe = cfg.ProbeInterval()
				m, err := New(cfg)
				require.NoError(t, err)
				conf, err := m.memberlistConfig()
				require.NoError(t, err)
				// Only the probe schedule is under test: no delegate of this package takes part.
				conf.Delegate, conf.Events, conf.Alive, conf.Conflict = nil, nil, nil, nil
				conf.Logger = stdlog.New(io.Discard, "", 0)
				recorders[i] = newProbeRecorder()
				conf.Ping = recorders[i]
				ml, err := memberlist.Create(conf)
				require.NoError(t, err)
				t.Cleanup(func() { _ = ml.Shutdown() })
				lists[i] = ml
				if i > 0 {
					_, err = ml.Join(addrs[:1])
					require.NoError(t, err)
				}
			}
			require.Eventually(t, func() bool {
				return !slices.ContainsFunc(lists, func(ml *memberlist.Memberlist) bool { return ml.NumMembers() != size })
			}, testWait, testPoll)
			for _, r := range recorders {
				r.reset()
			}
			time.Sleep(intervals * probe)

			// The slack absorbs the loopback round trip and scheduling delays. It stays under one interval, so a gap one
			// interval longer than probeWait, the case where a probe interval probes nobody, still fails.
			bound := time.Duration(probeWait(size))*probe + probe*3/4
			for i, r := range recorders {
				gaps := r.maxGaps()
				// memberlist names a node by its member ID.
				var others []string
				for j := range size {
					if j != i {
						others = append(others, strconv.Itoa(j))
					}
				}
				assert.ElementsMatchf(t, others, slices.Collect(maps.Keys(gaps)),
					"member %d: every other member acknowledged at least twice", i)
				for peer, gap := range gaps {
					assert.LessOrEqualf(t, gap, bound, "member %d probed %s after %v (probe interval %v)", i, peer, gap,
						probe)
				}
			}
		})
	}
}

// probeRecorder records when each probe of another member is acknowledged.
type probeRecorder struct {
	mu    sync.Mutex
	times map[string][]time.Time
}

// newProbeRecorder returns a recorder ready for acks: memberlist starts probing as soon as it is created.
func newProbeRecorder() *probeRecorder {
	return &probeRecorder{times: make(map[string][]time.Time)}
}

func (r *probeRecorder) AckPayload() []byte { return nil }

func (r *probeRecorder) NotifyPingComplete(other *memberlist.Node, _ time.Duration, _ []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.times[other.Name] = append(r.times[other.Name], time.Now())
}

// reset drops the acks recorded so far, such as those from before the group formed.
func (r *probeRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.times)
}

// maxGaps returns the longest time between two acknowledged probes of each member acknowledged at least twice.
func (r *probeRecorder) maxGaps() map[string]time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	gaps := make(map[string]time.Duration)
	for name, times := range r.times {
		for i := 1; i < len(times); i++ {
			gaps[name] = max(gaps[name], times[i].Sub(times[i-1]))
		}
	}
	return gaps
}

func TestGroupMembership(t *testing.T) {
	g := newTestGroup(t, "g", "a", "b", "c")
	g.startAll(t)
	g.waitFormed(t)

	units := []decision.HeldUnit{{ID: "u1", Collecting: true}, {ID: "u2"}}
	require.NoError(t, g.members["b"].Advertise(decision.Member{
		ID:    "b",
		State: decision.StateActive,
		Epoch: 3,
		Units: units,
	}, map[string]NodeID{"u2": {7}}))
	g.waitView(t, "the advertisement reaches the others", func(id string, v View) bool {
		if id == "b" {
			return true
		}
		p, ok := peerByID(v, "b")
		return ok && p.UnitsCurrent && p.Advertised.State == decision.StateActive && p.Advertised.Epoch == 3
	})
	p, _ := peerByID(g.members["a"].View(), "b")
	assert.Equal(t, decision.Member{
		ID:    "b",
		State: decision.StateActive,
		Epoch: 3,
		Units: units,
	}, p.Advertised)
	assert.Equal(t, map[string]NodeID{"u2": {7}}, p.Nodes)
	assert.Equal(t, "host-b", p.Name)
}

func TestFailureDetectedWithinTimeout(t *testing.T) {
	g := newTestGroup(t, "g", "a", "b", "c")
	g.startAll(t)
	g.waitFormed(t)

	stopped := time.Now()
	g.members["c"].Stop(false)
	g.waitViewOf(t, []string{"a", "b"}, "c failed", testFailureTimeout+testSlack, func(_ string, v View) bool {
		p, ok := peerByID(v, "c")
		return ok && p.State == Failed
	})
	t.Logf("failure detected after %v (bound %v)", time.Since(stopped), testFailureTimeout)
}

func TestGracefulLeaveAndRejoin(t *testing.T) {
	g := newTestGroup(t, "g", "a", "b")
	g.startAll(t)
	g.waitFormed(t)

	g.members["b"].Stop(true)
	g.waitViewOf(t, []string{"a"}, "b left", testWait, func(_ string, v View) bool {
		p, ok := peerByID(v, "b")
		return ok && p.State == Left
	})

	g.restart(t, "b")
	g.waitView(t, "b back", func(_ string, v View) bool { return allState(v, Alive) && len(v.Peers) == 1 })
}

func TestPartitionAndHeal(t *testing.T) {
	g := newTestGroup(t, "g", "a", "b", "c", "d")
	g.startAll(t)
	g.waitFormed(t)

	g.net.Isolate(g.addrs["d"], g.allAddrs())
	cut := time.Now()
	g.waitViewOf(t, []string{"a", "b", "c"}, "the majority sees d failed", testFailureTimeout+testSlack,
		func(_ string, v View) bool {
			p, ok := peerByID(v, "d")
			return ok && p.State == Failed
		})
	g.waitViewOf(t, []string{"d"}, "d sees every other member failed", testFailureTimeout+testSlack,
		func(_ string, v View) bool { return allState(v, Failed) })
	t.Logf("partition seen by both sides after %v (bound %v)", time.Since(cut), testFailureTimeout)

	g.net.Heal()
	g.waitView(t, "the partition heals", func(_ string, v View) bool { return len(v.Peers) == 3 && allState(v, Alive) })
}

// A round of rejoins takes about one network timeout however many configured peers do not answer, so a member
// cut off from several peers still tries each of them once per failure timeout.
func TestRejoinRoundIsBoundedByOneTimeout(t *testing.T) {
	g := newTestGroup(t, "g", "a", "b", "c", "d")
	// A name with two silent addresses, as a name of several hosts.
	silent := []string{peertest.FreeAddr(t), peertest.FreeAddr(t)}
	g.cfgs["a"].Peers = append(g.cfgs["a"].Peers, "silent.test")
	g.cfgs["a"].lookup = lookupNames(map[string][]string{"silent.test": silent})
	g.net.HoldBlockedDials()
	g.net.Isolate(g.addrs["a"], append(g.allAddrs(), silent...))
	g.start(t, "a")

	start := time.Now()
	g.members["a"].rejoin(context.Background())
	elapsed := time.Since(start)
	assert.Less(t, elapsed, 2*testFailureTimeout, "a round of rejoins to three silent peers and a silent name")
}

// A name that resolves to every member, its own address included, joins the members that carry it.
func TestSharedNameJoinsTheGroup(t *testing.T) {
	g := newTestGroup(t, "g", "a", "b", "c")
	for _, id := range g.ids {
		g.cfgs[id].Peers = []string{"group.test"}
		g.cfgs[id].lookup = lookupNames(map[string][]string{"group.test": g.allAddrs()})
	}
	g.startAll(t)
	g.waitFormed(t)
}

// A peer entry that names a host is joined at the addresses the name resolves to.
func TestNamedPeerIsJoined(t *testing.T) {
	g := newTestGroup(t, "g", "a", "b")
	_, port, err := net.SplitHostPort(g.addrs["b"])
	require.NoError(t, err)
	g.cfgs["a"].Peers = []string{"b.test:" + port}
	g.cfgs["a"].lookup = lookupNames(map[string][]string{"b.test": {g.addrs["b"]}})
	g.cfgs["b"].Peers = nil
	g.start(t, "b")
	g.start(t, "a")

	g.waitViewOf(t, []string{"a"}, "b joined by its name", testWait, func(_ string, v View) bool {
		p, ok := peerByID(v, "b")
		return ok && p.State == Alive
	})
	assert.Empty(t, g.members["a"].View().Unreached())
}

// A departed member is forgotten when memberlist forgets it: a member nobody configured leaves the view, and a
// configured peer is shown by its address as failed.
func TestDepartedMembersAreForgotten(t *testing.T) {
	const forgetAfter = 2 * testFailureTimeout
	g := newTestGroup(t, "g", "a", "b", "c")
	for _, id := range g.ids {
		g.cfgs[id].forgetAfter = forgetAfter
	}
	g.startAll(t)
	g.waitFormed(t)

	x := g.add(t, "x", "g", testKey, g.addrs["a"])
	x.cfg.forgetAfter = forgetAfter
	require.NoError(t, x.Start())
	g.waitViewOf(t, []string{"a", "b"}, "x joined", testWait, func(_ string, v View) bool {
		p, ok := peerByID(v, "x")
		return ok && p.State == Alive
	})

	x.Stop(false)
	g.members["c"].Stop(false)
	g.waitViewOf(t, []string{"a", "b"}, "x and c failed", testFailureTimeout+testSlack, func(_ string, v View) bool {
		px, okx := peerByID(v, "x")
		pc, okc := peerByID(v, "c")
		return okx && okc && px.State == Failed && pc.State == Failed
	})
	// Forgotten within the retention plus one rejoin round.
	g.waitViewOf(t, []string{"a", "b"}, "x and c forgotten", forgetAfter+testFailureTimeout+testSlack,
		func(_ string, v View) bool {
			_, okx := peerByID(v, "x")
			_, okc := peerByID(v, "c")
			return !okx && !okc
		})
	assert.Equal(t, []string{g.addrs["c"]}, g.members["a"].View().Unreached())
}

func TestForeignTrafficIsRefused(t *testing.T) {
	tests := map[string]struct {
		group string
		key   []byte
	}{
		"another key":   {group: "g", key: bytes.Repeat([]byte{8}, KeySize)},
		"another group": {group: "other", key: testKey},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var logs syncBuffer
			logger.Level.Set(slog.LevelDebug)
			t.Cleanup(func() { logger.Level.Set(slog.LevelInfo) })

			g := newTestGroup(t, "g", "a", "b")
			g.logger = logger.NewWithWriter(&logs)
			g.startAll(t)
			g.waitFormed(t)

			intruder := g.add(t, "x", tc.group, tc.key, g.addrs["a"])
			require.NoError(t, intruder.Start())

			// Several join attempts and probe rounds pass without either side admitting the other.
			time.Sleep(3 * testFailureTimeout)
			for _, id := range []string{"a", "b"} {
				_, ok := peerByID(g.members[id].View(), "x")
				assert.False(t, ok, "member %s admitted the intruder", id)
			}
			assert.Empty(t, intruder.View().Peers)

			out := logs.String()
			for _, key := range [][]byte{testKey, tc.key} {
				assert.NotContains(t, out, string(key))
				assert.NotContains(t, out, base64.StdEncoding.EncodeToString(key))
				assert.NotContains(t, out, fmt.Sprintf("%x", key))
			}
		})
	}
}

// Each configured entry reports the members at its addresses: one member, several, none, this member itself, and
// none yet while its first lookup has not completed. A failed first lookup completes it.
func TestViewEntries(t *testing.T) {
	g := newTestGroup(t, "g", "a", "b", "c")
	absent := peertest.FreeAddr(t)
	_, port, err := net.SplitHostPort(g.addrs["a"])
	require.NoError(t, err)
	names := map[string][]string{
		"both.test": {g.addrs["b"], g.addrs["c"]},
		"self.test": {g.addrs["a"]},
	}
	g.cfgs["a"].Peers = []string{
		g.addrs["b"],
		g.addrs["a"],
		"both.test:" + port,
		"self.test:" + port,
		absent,
		"broken.test:" + port,
		"slow.test:" + port,
	}
	g.cfgs["a"].lookup = func(ctx context.Context, hostPort string, timeout time.Duration) ([]string, error) {
		host, _, err := net.SplitHostPort(hostPort)
		if err != nil {
			return nil, err
		}
		switch host {
		case "broken.test":
			return nil, errors.New("no such host")
		case "slow.test":
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return lookupNames(names)(ctx, hostPort, timeout)
	}
	g.startAll(t)

	want := []Entry{
		{Entry: g.addrs["b"], LookedUp: true, Members: []string{"b"}},
		{Entry: g.addrs["a"], LookedUp: true, Self: true},
		{Entry: "both.test:" + port, LookedUp: true, Members: []string{"b", "c"}},
		{Entry: "self.test:" + port, LookedUp: true, Self: true},
		{Entry: absent, LookedUp: true},
		{Entry: "broken.test:" + port, LookedUp: true},
		{Entry: "slow.test:" + port},
	}
	g.waitViewOf(t, []string{"a"}, "entries matched", testWait, func(_ string, v View) bool {
		return assert.ObjectsAreEqual(want, v.Entries)
	})
	assert.Equal(t, want, g.members["a"].View().Entries)
	assert.Equal(t, []string{absent, "broken.test:" + port, "slow.test:" + port}, g.members["a"].View().Unreached())
}

// A lookup that changes an entry's addresses signals a change of the view, also when no join follows: here a name
// that did not resolve comes to name this member.
func TestLookupChangeIsSignaled(t *testing.T) {
	g := newTestGroup(t, "g", "a")
	_, port, err := net.SplitHostPort(g.addrs["a"])
	require.NoError(t, err)
	entry := "self.test:" + port
	var resolves atomic.Bool
	g.cfgs["a"].Peers = []string{entry}
	g.cfgs["a"].lookup = func(ctx context.Context, hostPort string, timeout time.Duration) ([]string, error) {
		if !resolves.Load() {
			return nil, errors.New("no such host")
		}
		return []string{g.addrs["a"]}, nil
	}
	g.start(t, "a")
	m := g.members["a"]
	require.Eventually(t, func() bool { return m.View().Entries[0].LookedUp }, testWait, 10*time.Millisecond)

	resolves.Store(true)
	for {
		select {
		case <-m.Changes():
			if m.View().Entries[0].Self {
				return
			}
		case <-time.After(2*testFailureTimeout + testSlack):
			t.Fatalf("no change signaled for the lookup; entry %+v", m.View().Entries[0])
		}
	}
}

// A configured peer that matches no member is listed once, however often or in whatever spelling the configuration
// repeats it.
func TestUnreachedPeers(t *testing.T) {
	g := newTestGroup(t, "g", "a")
	absent := peertest.FreeAddr(t)
	host, port, err := net.SplitHostPort(absent)
	require.NoError(t, err)
	g.cfgs["a"].Peers = append(g.cfgs["a"].Peers,
		absent,
		absent,
		"["+host+"]:"+port,
		"[::ffff:"+host+"]:"+port,
		"Absent.test:"+port,
		"absent.TEST:"+port,
		"[0:0::1]:"+port,
		"[::1]:"+port,
	)
	g.cfgs["a"].lookup = lookupNames(map[string][]string{"absent.test": {absent}})
	g.startAll(t)
	assert.Equal(t, []string{absent, "Absent.test:" + port, "[0:0::1]:" + port}, g.members["a"].View().Unreached())
}

func TestStopWithoutStart(t *testing.T) {
	m, err := New(Config{
		Group:          "g",
		ID:             "a",
		Listen:         "127.0.0.1:7946",
		Key:            testKey,
		FailureTimeout: time.Second,
	})
	require.NoError(t, err)
	m.Stop(true)
	m.Stop(false)
}

// A leaving notice shows the member as left whether it arrives before or after the member is reported departed;
// a notice for a member still alive only marks it, as the departure is yet to be reported.
func TestLeavingNotice(t *testing.T) {
	departed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	noticed := departed.Add(time.Second)
	tests := map[string]struct {
		state     MemberState
		wantState MemberState
		wantSince time.Time
	}{
		"alive member": {
			state:     Alive,
			wantState: Alive,
			wantSince: departed,
		},
		"member already reported failed": {
			state:     Failed,
			wantState: Left,
			wantSince: noticed,
		},
		"member already left": {
			state:     Left,
			wantState: Left,
			wantSince: departed,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			m, err := New(Config{
				Group:          "g",
				ID:             "a",
				Listen:         "127.0.0.1:7946",
				Key:            testKey,
				FailureTimeout: time.Second,
			})
			require.NoError(t, err)
			m.now = func() time.Time { return noticed }
			m.records["b"] = &record{
				id:      "b",
				address: "127.0.0.2:7946",
				state:   tc.state,
				since:   departed,
			}
			msg, err := EncodeLeaving("b")
			require.NoError(t, err)

			m.receiveLeaving(msg)

			p, ok := peerByID(m.View(), "b")
			require.True(t, ok)
			assert.Equal(t, tc.wantState, p.State)
			assert.Equal(t, tc.wantSince, p.Since)
			assert.True(t, m.records["b"].leaving)
		})
	}
}

func TestSplitLevel(t *testing.T) {
	tests := map[string]struct {
		line      string
		wantLevel string
		wantMsg   string
	}{
		"warning":      {line: "[WARN] memberlist: Refuting a suspect message", wantLevel: "WARN", wantMsg: "Refuting a suspect message"},
		"error":        {line: "[ERR] memberlist: Failed to send", wantLevel: "ERR", wantMsg: "Failed to send"},
		"no level":     {line: "plain text", wantMsg: "plain text"},
		"open bracket": {line: "[WARN no close", wantMsg: "[WARN no close"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			level, msg := splitLevel(tc.line)
			assert.Equal(t, tc.wantLevel, level)
			assert.Equal(t, tc.wantMsg, msg)
		})
	}
}

// testGroup runs members of one group on loopback, each on its own port, over a network that can drop traffic.
type testGroup struct {
	group   string
	net     *peertest.Network
	logger  *logger.Logger
	ids     []string
	addrs   map[string]string
	cfgs    map[string]*Config
	members map[string]*Membership
}

func newTestGroup(t *testing.T, group string, ids ...string) *testGroup {
	g := &testGroup{
		group:   group,
		net:     peertest.NewNetwork(),
		ids:     ids,
		addrs:   make(map[string]string),
		cfgs:    make(map[string]*Config),
		members: make(map[string]*Membership),
	}
	for _, id := range ids {
		g.addrs[id] = peertest.FreeAddr(t)
	}
	for _, id := range ids {
		var peers []string
		for _, other := range ids {
			if other != id {
				peers = append(peers, g.addrs[other])
			}
		}
		g.cfgs[id] = g.config(id, group, testKey, peers)
	}
	t.Cleanup(func() {
		for _, m := range g.members {
			m.Stop(false)
		}
	})
	return g
}

func (g *testGroup) config(id, group string, key []byte, peers []string) *Config {
	return &Config{
		Group:          group,
		ID:             id,
		Name:           "host-" + id,
		Peers:          peers,
		Key:            key,
		FailureTimeout: testFailureTimeout,
	}
}

func (g *testGroup) startAll(t *testing.T) {
	for _, id := range g.ids {
		g.start(t, id)
	}
}

func (g *testGroup) start(t *testing.T, id string) {
	cfg := *g.cfgs[id]
	cfg.Listen = g.addrs[id]
	cfg.Logger = g.logger
	cfg.NewTransport = g.net.Transport(cfg.Listen)
	m, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, m.Start())
	g.members[id] = m
}

func (g *testGroup) restart(t *testing.T, id string) {
	g.members[id].Stop(false)
	// The port is free once the listener is shut down.
	require.Eventually(t, func() bool {
		cfg := *g.cfgs[id]
		cfg.Listen = g.addrs[id]
		cfg.Logger = g.logger
		cfg.NewTransport = g.net.Transport(cfg.Listen)
		m, err := New(cfg)
		require.NoError(t, err)
		if m.Start() != nil {
			return false
		}
		g.members[id] = m
		return true
	}, testWait, 50*time.Millisecond)
}

// add creates a member that is not part of the group's configuration. It is stopped when the test ends.
func (g *testGroup) add(t *testing.T, id, group string, key []byte, peers ...string) *Membership {
	cfg := g.config(id, group, key, peers)
	cfg.Listen = peertest.FreeAddr(t)
	cfg.Logger = g.logger
	cfg.NewTransport = g.net.Transport(cfg.Listen)
	m, err := New(*cfg)
	require.NoError(t, err)
	t.Cleanup(func() { m.Stop(false) })
	return m
}

// lookupNames resolves the given host names, in any letter case, to their addresses, and other entries by DNS.
func lookupNames(names map[string][]string) func(ctx context.Context, hostPort string, timeout time.Duration) ([]string, error) {
	return func(ctx context.Context, hostPort string, timeout time.Duration) ([]string, error) {
		host, _, err := net.SplitHostPort(hostPort)
		if err != nil {
			return nil, err
		}
		if addrs, ok := names[strings.ToLower(host)]; ok {
			return addrs, nil
		}
		return resolve(ctx, hostPort, timeout)
	}
}

func (g *testGroup) allAddrs() []string {
	var addrs []string
	for _, id := range g.ids {
		addrs = append(addrs, g.addrs[id])
	}
	return addrs
}

// waitFormed waits until every member sees every other member alive and no configured peer unreached.
func (g *testGroup) waitFormed(t *testing.T) {
	t.Helper()
	g.waitView(t, "group formed", func(_ string, v View) bool {
		return len(v.Peers) == len(g.ids)-1 && allState(v, Alive) && len(v.Unreached()) == 0
	})
}

func (g *testGroup) waitView(t *testing.T, what string, ok func(id string, v View) bool) {
	t.Helper()
	g.waitViewOf(t, g.ids, what, testWait, ok)
}

func (g *testGroup) waitViewOf(t *testing.T, ids []string, what string, within time.Duration, ok func(id string, v View) bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		all := true
		for _, id := range ids {
			if !ok(id, g.members[id].View()) {
				all = false
				break
			}
		}
		if all {
			return
		}
		if time.Now().After(deadline) {
			for _, id := range ids {
				t.Logf("view of %s: %+v", id, g.members[id].View())
			}
			t.Fatalf("%s: not reached within %v", what, within)
		}
		time.Sleep(testPoll)
	}
}

func peerByID(v View, id string) (Peer, bool) {
	for _, p := range v.Peers {
		if p.ID == id {
			return p, true
		}
	}
	return Peer{}, false
}

func allState(v View, s MemberState) bool {
	for _, p := range v.Peers {
		if p.State != s {
			return false
		}
	}
	return true
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
