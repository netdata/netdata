// SPDX-License-Identifier: GPL-3.0-or-later

package ntpd

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

const peerDiscoveryInterval = 3 * time.Minute

// Reference clocks have pseudo-addresses in this network, such as 127.127.1.0.
var loopbackNet = netip.MustParsePrefix("127.0.0.0/8")

// peer is a remote address that ntpd polls. Several associations can share one.
type peer struct {
	labels metrix.LabelSet
	values readings
}

func (c *Collector) newPeer(addr string) *peer {
	return &peer{
		labels: c.metrics.meter.LabelSet(metrix.Label{
			Key:   "peer_address",
			Value: addr,
		}),
		values: newReadings(len(peerFields)),
	}
}

func (c *Collector) discoverPeersIfDue(ctx context.Context) error {
	now := c.now()
	if now.Sub(c.lastPeerDiscovery) <= peerDiscoveryInterval {
		return nil
	}

	if err := c.discoverPeers(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.Limit("ntpd:peer-list", 1, time.Hour).Warning(err)
	}
	c.lastPeerDiscovery = now

	return nil
}

// discoverPeers replaces the peers with the addresses of the current associations. When the list of associations
// fails, it keeps the peers but reads none until the next discovery, so their charts get gaps.
func (c *Collector) discoverPeers(ctx context.Context) error {
	ids, err := c.client.associations()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		c.peerAssocIDs = nil
		return fmt.Errorf("query ntpd associations: %w", err)
	}

	peers := make(map[string]*peer)
	var assocIDs []uint16
	for _, id := range ids {
		vars, err := c.client.peerVariables(id)
		if ctx.Err() != nil {
			// A partial list would retire the peers not read yet.
			return ctx.Err()
		}
		if err != nil {
			c.Debugf("query ntpd association %d during peer discovery: %v", id, err)
			continue
		}

		addr, ok := peerAddress(vars)
		if !ok {
			continue
		}
		if peers[addr] == nil {
			peers[addr] = c.newPeer(addr)
		}
		assocIDs = append(assocIDs, id)
	}

	c.peers, c.peerAssocIDs = peers, assocIDs

	return nil
}

// readPeers reads the variables of the discovered associations. A peer keeps its charts with gaps when its reading
// fails.
func (c *Collector) readPeers(ctx context.Context) {
	for _, p := range c.peers {
		p.values.reset()
	}

	for _, id := range c.peerAssocIDs {
		if ctx.Err() != nil {
			return
		}

		vars, err := c.client.peerVariables(id)
		if err != nil {
			c.Limit("ntpd:peer-info", 1, time.Hour).Warningf("query ntpd association %d: %v", id, err)
			continue
		}

		// An association can change its address between discoveries. Only the discovered addresses are read.
		if addr, ok := peerAddress(vars); ok && c.peers[addr] != nil {
			c.peers[addr].values.update(peerFields, vars)
		}
	}
}

func (c *Collector) peersMeasured() bool {
	for _, p := range c.peers {
		if p.values.measured() {
			return true
		}
	}
	return false
}

// peerAddress returns the remote address of an association. Reference clocks and associations without a resolved
// server, which report 0.0.0.0, have none.
func peerAddress(vars map[string]string) (string, bool) {
	addr, err := netip.ParseAddr(vars["srcadr"])
	if err != nil || addr == netip.IPv4Unspecified() || loopbackNet.Contains(addr) {
		return "", false
	}
	return addr.String(), true
}
