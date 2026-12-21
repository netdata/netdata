// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"context"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/memberlist"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer/peertest"
)

// Two concurrent joins and a shared DNS answer must all identify the right endpoint, even if the
// other members are already visible through gossip. Only the last name dropping an address retires it.
func TestAlternateAddressDNS(t *testing.T) {
	g := newTestGroup(t, "g", "a", "b", "c")
	first, second := peertest.FreeAddr(t), peertest.FreeAddr(t)
	g.net.ForwardTCP(first, g.addrs["b"])
	g.net.ForwardTCP(second, g.addrs["c"])
	var step atomic.Int32
	g.cfgs["a"].Peers = []string{"one.test", "both.test", second}
	g.cfgs["a"].lookup = func(ctx context.Context, hostPort string, timeout time.Duration) ([]string, error) {
		host, _, err := net.SplitHostPort(hostPort)
		if err != nil {
			return nil, err
		}
		switch host {
		case "one.test":
			if s := step.Load(); s == 1 || s == 2 {
				return []string{g.addrs["a"]}, nil
			}
			return []string{first}, nil
		case "both.test":
			if step.Load() >= 2 {
				return []string{second}, nil
			}
			return []string{first, second}, nil
		}
		return resolve(ctx, hostPort, timeout)
	}
	g.startAll(t)
	wait := func(one, both []string) {
		t.Helper()
		g.waitViewOf(t, []string{"a"}, "resolved peer identities", testWait, func(_ string, v View) bool {
			e := v.ConfiguredPeers
			return len(v.Unmatched()) == 0 && slices.Equal(e[0].Members, one) && slices.Equal(e[1].Members, both) &&
				slices.Equal(e[2].Members, []string{"c"})
		})
	}
	wait([]string{"b"}, []string{"b", "c"})
	a := g.members["a"]
	dials := g.net.Dials(first)
	step.Store(1)
	a.rejoin(t.Context())
	wait(nil, []string{"b", "c"})
	a.rejoin(t.Context())
	assert.Equal(t, dials, g.net.Dials(first), "still reachable through the shared name")

	step.Store(2)
	a.rejoin(t.Context())
	wait(nil, []string{"c"})
	g.net.ForwardTCP(first, g.addrs["c"])
	step.Store(3)
	a.rejoin(t.Context())
	wait([]string{"c"}, []string{"c"})
	assert.Greater(t, g.net.Dials(first), dials, "rediscovered address verified again")
}

// The returning member can ask for proof while the survivor still sees it as left. Both directions
// should verify on readmission, even when the next scheduled join is several seconds away.
func TestAlternateAddressGracefulRestart(t *testing.T) {
	tests := map[string]struct {
		broken, sending, removed bool
	}{
		"reachable":                  {},
		"former address unreachable": {broken: true},
		"old challenge in flight":    {sending: true},
		"DNS dropped the address":    {removed: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			g := newTestGroup(t, "g", "a", "b")
			toA, toB := peertest.FreeAddr(t), peertest.FreeAddr(t)
			g.net.ForwardTCP(toA, g.addrs["a"])
			g.net.ForwardTCP(toB, g.addrs["b"])
			const interval = 5 * time.Second
			g.cfgs["a"].FailureTimeout = interval
			g.cfgs["b"].FailureTimeout = interval
			var removed atomic.Bool
			g.cfgs["a"].Peers = []string{"peer.test"}
			g.cfgs["a"].lookup = func(context.Context, string, time.Duration) ([]string, error) {
				if removed.Load() {
					return []string{g.addrs["a"]}, nil
				}
				return []string{toB}, nil
			}
			g.cfgs["b"].Peers = nil
			g.start(t, "b")
			g.start(t, "a")
			g.waitFormed(t)

			g.members["b"].Stop(true)
			g.waitViewOf(t, []string{"a"}, "b left", testWait, func(_ string, v View) bool {
				p, ok := peerByID(v, "b")
				return ok && p.State == Left && len(v.Unmatched()) == 0
			})
			a := g.members["a"]
			switch {
			case tc.removed:
				// The lookup completed but another join in this round has not finished yet.
				removed.Store(true)
				a.rejoinPeer(t.Context(), "peer.test")
			case tc.sending:
				// Hold a pre-admission challenge in the transport across the restart.
				blocked := peertest.FreeAddr(t)
				g.net.ForwardTCP(toB, blocked)
				g.net.HoldBlockedDials()
				g.net.Isolate(g.addrs["a"], []string{blocked})
				before := g.net.Dials(toB)
				a.verifyAddress(toB)
				require.Eventually(t, func() bool { return g.net.Dials(toB) > before }, time.Second, testPoll)
				g.net.ForwardTCP(toB, g.addrs["b"])
			case tc.broken:
				g.net.ForwardTCP(toB, peertest.FreeAddr(t))
			}
			dials := g.net.Dials(toB)
			g.cfgs["b"].Peers = []string{toA}
			g.restart(t, "b")
			g.waitViewOf(t, g.ids, "fresh address verification before the next join", interval/2,
				func(id string, v View) bool {
					if len(v.Peers) != 1 || v.Peers[0].State != Alive {
						return false
					}
					if tc.removed && id == "a" {
						return v.ConfiguredPeers[0].Self
					}
					if tc.broken && id == "a" {
						return g.net.Dials(toB) > dials && slices.Equal(v.Unmatched(), []string{"peer.test"})
					}
					return slices.Equal(v.ConfiguredPeers[0].Members, []string{v.Peers[0].ID})
				})
			if tc.removed {
				assert.Never(t, func() bool { return g.net.Dials(toB) > dials }, 150*time.Millisecond, testPoll)
			}
			if tc.broken {
				dials = g.net.Dials(toB)
				a.rejoin(t.Context())
				assert.Greater(t, g.net.Dials(toB), dials, "failed verification must not suppress a join")
				assert.Equal(t, []string{"peer.test"}, a.View().Unmatched())
			}
		})
	}
}

// A member with the original delegate understands joins but cannot answer identity requests.
type legacyDelegate struct {
	memberlist.Delegate
	seen chan identityMessage
}

func (d legacyDelegate) NotifyMsg(b []byte) {
	if messageKind(b) == kindIdentityRequest {
		if msg, err := decodeIdentity(b, kindIdentityRequest); err == nil {
			select {
			case d.seen <- msg:
			default:
			}
		}
		return
	}
	d.Delegate.NotifyMsg(b)
}

func TestAlternateAddressRequiresReply(t *testing.T) {
	g := newTestGroup(t, "g", "a", "b")
	alias := peertest.FreeAddr(t)
	g.net.ForwardTCP(alias, g.addrs["b"])
	g.cfgs["a"].Peers = []string{alias}
	b := g.newMember(t, *g.cfgs["b"], g.addrs["b"])
	conf, err := b.memberlistConfig()
	require.NoError(t, err)
	seen := make(chan identityMessage, 1)
	conf.Delegate = legacyDelegate{
		Delegate: conf.Delegate,
		seen:     seen,
	}
	ml, err := memberlist.Create(conf)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ml.Shutdown()) })
	g.start(t, "a")
	a := g.members["a"]
	request := func() identityMessage {
		t.Helper()
		select {
		case msg := <-seen:
			return msg
		case <-time.After(testWait):
			t.Fatal("no identity request")
			return identityMessage{}
		}
	}
	first := request()
	require.Equal(t, []string{alias}, a.View().Unmatched())
	require.Equal(t, "a", first.member)
	second := request()
	require.NotEqual(t, first.token, second.token)
	require.Equal(t, []string{alias}, a.View().Unmatched())

	d := delegate{m: a}
	reply := identityMessage{
		member:  "b",
		via:     alias,
		address: g.addrs["b"],
		token:   first.token,
	}
	d.NotifyMsg(reply.encode(kindIdentityReply))
	assert.Equal(t, []string{alias}, a.View().Unmatched(), "superseded reply")
	reply.token = second.token
	reply.address = alias
	d.NotifyMsg(reply.encode(kindIdentityReply))
	assert.Equal(t, []string{alias}, a.View().Unmatched(), "conflicting advertised address")
	reply.address = g.addrs["b"]
	d.NotifyMsg(reply.encode(kindIdentityReply))
	assert.Empty(t, a.View().Unmatched())
}

// A delayed response must not bind an address to a member that reappeared via another peer.
// Deliver memberlist's callbacks in order to exercise the interval between a leave and readmission.
func TestAlternateAddressReadmission(t *testing.T) {
	m := newUnitsMember(t, "a")
	const addr = "127.0.0.1:8000"
	m.cfg.Peers = []string{addr}
	m.resolved[addr] = []string{addr}
	knowMember(t, m, "b")
	d := delegate{m: m}
	msg := identityMessage{
		member:  "b",
		via:     addr,
		address: m.records["b"].address,
		token:   [16]byte{1},
	}
	register := func() {
		m.aliases[addr] = &addressAlias{
			member:     m.aliasAt(addr),
			token:      msg.token,
			admissions: m.admissions,
			expires:    m.now().Add(time.Second),
		}
	}
	register()
	m.aliases[addr].expires = m.now()
	d.NotifyMsg(msg.encode(kindIdentityReply))
	require.Equal(t, []string{addr}, m.View().Unmatched(), "expired reply")
	msg.token[0]++
	register()
	d.NotifyMsg(msg.encode(kindIdentityReply))
	require.Empty(t, m.View().Unmatched())
	d.NotifyLeave(&memberlist.Node{Name: "b"})
	require.False(t, m.aliveAt(addr))
	require.Empty(t, m.View().Unmatched())
	msg.token[0]++
	register()
	knowMember(t, m, "b")
	require.Equal(t, []string{addr}, m.View().Unmatched(), "gossip cannot renew a verified address")
	d.NotifyMsg(msg.encode(kindIdentityReply))
	assert.Equal(t, []string{addr}, m.View().Unmatched())
	assert.False(t, m.aliveAt(addr))
	msg.token[0]++
	register()
	reply := msg.encode(kindIdentityReply)
	d.NotifyMsg(reply)
	assert.True(t, m.aliveAt(addr))

	// Drain the coalesced change and replay while the same member still owns the alias.
	require.NotEmpty(t, m.Changes())
	<-m.Changes()
	d.NotifyMsg(reply)
	assert.Empty(t, m.Changes(), "a consumed reply must not signal another change")

	metadata, err := encodeMeta(m.records["b"].meta)
	require.NoError(t, err)
	d.NotifyJoin(&memberlist.Node{
		Name: "c",
		Addr: net.ParseIP("127.0.0.1"),
		Port: 8000,
		Meta: metadata,
	})
	require.Equal(t, []string{"c"}, m.View().ConfiguredPeers[0].Members, "exact live owner supersedes the alias")
	d.NotifyLeave(&memberlist.Node{Name: "c"})
	require.False(t, m.aliveAt(addr))
	msg.token[0]++
	register()
	d.NotifyMsg(msg.encode(kindIdentityReply))
	assert.Equal(t, []string{"b"}, m.View().ConfiguredPeers[0].Members, "live alias supersedes departed exact owner")
}
