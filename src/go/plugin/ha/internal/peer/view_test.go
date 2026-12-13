// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer/peertest"
)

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

	want := []ConfiguredPeer{
		{Entry: g.addrs["b"], LookedUp: true, Members: []string{"b"}},
		{Entry: g.addrs["a"], LookedUp: true, Self: true},
		{Entry: "both.test:" + port, LookedUp: true, Members: []string{"b", "c"}},
		{Entry: "self.test:" + port, LookedUp: true, Self: true},
		{Entry: absent, LookedUp: true},
		{Entry: "broken.test:" + port, LookedUp: true},
		{Entry: "slow.test:" + port},
	}
	g.waitViewOf(t, []string{"a"}, "entries matched", testWait, func(_ string, v View) bool {
		return assert.ObjectsAreEqual(want, v.ConfiguredPeers)
	})
	assert.Equal(t, want, g.members["a"].View().ConfiguredPeers)
	assert.Equal(t, []string{absent, "broken.test:" + port, "slow.test:" + port}, g.members["a"].View().Unmatched())
}

// A configured peer that matches no member is listed once, however often or in whatever spelling the configuration
// repeats it.
func TestUnmatchedPeers(t *testing.T) {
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
	assert.Equal(t, []string{absent, "Absent.test:" + port, "[0:0::1]:" + port}, g.members["a"].View().Unmatched())
}
