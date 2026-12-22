// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer/peertest"
)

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
	assert.Empty(t, g.members["a"].View().Unmatched())
}

// Only a knows how to join b. The departed record still explains the configured entry but must not stop retries.
func TestAlternateAddressRejoins(t *testing.T) {
	for name, departure := range map[string]MemberState{"failure": Failed, "graceful leave": Left} {
		t.Run(name, func(t *testing.T) {
			g := newTestGroup(t, "g", "a", "b")
			alias := peertest.FreeAddr(t)
			g.net.ForwardTCP(alias, g.addrs["b"])
			g.cfgs["a"].Peers = []string{alias}
			g.cfgs["b"].Peers = nil
			g.start(t, "b")
			g.start(t, "a")

			wait := func(state MemberState) {
				t.Helper()
				g.waitViewOf(t, []string{"a"}, "alternate address matches b "+state.String(), testWait,
					func(_ string, v View) bool {
						p, ok := peerByID(v, "b")
						return ok && p.State == state && p.Address == g.addrs["b"] &&
							slices.Equal(v.ConfiguredPeers[0].Members, []string{"b"})
					})
			}
			wait(Alive)
			dials := g.net.Dials(alias)
			require.Positive(t, dials)
			for range 3 {
				g.members["a"].rejoin(t.Context())
			}
			assert.Equal(t, dials, g.net.Dials(alias), "no repeated joins while b is alive")

			g.members["b"].Stop(departure == Left)
			wait(departure)
			require.Eventually(t, func() bool {
				return g.net.Dials(alias) > dials
			}, testFailureTimeout+testSlack, testPoll, "rejoin resumes before the record is forgotten")
			g.restart(t, "b")
			wait(Alive)
		})
	}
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
	assert.Equal(t, []string{g.addrs["c"]}, g.members["a"].View().Unmatched())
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
	require.Eventually(t, func() bool { return m.View().ConfiguredPeers[0].LookedUp }, testWait, 10*time.Millisecond)

	resolves.Store(true)
	for {
		select {
		case <-m.Changes():
			if m.View().ConfiguredPeers[0].Self {
				return
			}
		case <-time.After(2*testFailureTimeout + testSlack):
			t.Fatalf("no change signaled for the lookup; entry %+v", m.View().ConfiguredPeers[0])
		}
	}
}
