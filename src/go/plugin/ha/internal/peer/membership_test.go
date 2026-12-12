// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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

func TestGroupMembership(t *testing.T) {
	g := newTestGroup(t, "g", "a", "b", "c")
	g.startAll(t)
	g.waitFormed(t)

	units := []decision.AdvertisedUnit{{ID: "u1", Collecting: true}, {ID: "u2"}}
	require.NoError(t, g.members["b"].Advertise(decision.Member{
		ID:    "b",
		Role:  decision.RoleActive,
		Epoch: 3,
		Units: units,
	}, map[string]NodeID{"u2": {7}}))
	g.waitView(t, "the advertisement reaches the others", func(id string, v View) bool {
		if id == "b" {
			return true
		}
		p, ok := peerByID(v, "b")
		return ok && slices.Equal(p.Advertised.Units, units) && p.Advertised.Role == decision.RoleActive &&
			p.Advertised.Epoch == 3
	})
	p, _ := peerByID(g.members["a"].View(), "b")
	assert.Equal(t, decision.Member{
		ID:    "b",
		Role:  decision.RoleActive,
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
			msg, err := encodeLeaving("b")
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

// waitFormed waits until every member sees every other member alive and no configured peer unmatched.
func (g *testGroup) waitFormed(t *testing.T) {
	t.Helper()
	g.waitView(t, "group formed", func(_ string, v View) bool {
		return len(v.Peers) == len(g.ids)-1 && allState(v, Alive) && len(v.Unmatched()) == 0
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
