// SPDX-License-Identifier: GPL-3.0-or-later

package ntpd

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"
)

const findPeersEvery = 3 * time.Minute

// Check discovers the same peer inventory as Collect, but only needs to read
// peer measurements if the system response alone cannot establish readiness.
func (c *Collector) collect(ctx context.Context, checkOnly bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.client == nil {
		client, err := c.newClient(c.Config)
		if err != nil {
			return fmt.Errorf("creating NTP client: %w", err)
		}
		c.client = client
	}

	info, err := c.client.systemInfo()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("querying NTP system info: %w", err)
	}
	system := emptyReadings(systemVariables)
	measured := system.read(systemVariables, info)

	if c.CollectPeers {
		if now := c.now(); now.Sub(c.findPeersTime) > findPeersEvery {
			if err := c.findPeers(ctx); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				c.Limit("ntpd:peer-list", 1, time.Hour).Warning(err)
			}
			c.findPeersTime = now
		}
		if checkOnly && measured {
			return nil
		}
		if c.readPeers(ctx) {
			measured = true
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if !measured {
		return errors.New("no metrics collected")
	}
	if !checkOnly {
		c.writeMetrics(system)
	}
	return nil
}

func (c *Collector) findPeers(ctx context.Context) error {
	ids, err := c.client.peerIDs()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		// Suspend polling until the next refresh, but keep the known peers as gaps.
		c.peerIDs = nil
		return fmt.Errorf("querying NTP peers: %w", err)
	}

	peers := make(map[string]*peer)
	var active []uint16
	for _, id := range ids {
		info, err := c.client.peerInfo(id)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			c.Debugf("querying NTP peer %d during discovery: %v", id, err)
			continue
		}
		addr, err := netip.ParseAddr(info["srcadr"])
		if err != nil || c.peerIPAddrFilter.Contains(addr) {
			continue
		}

		key := addr.String()
		if peers[key] == nil {
			peers[key] = c.newPeer(key)
		}
		active = append(active, id)
	}

	c.peers, c.peerIDs = peers, active
	return nil
}

func (c *Collector) readPeers(ctx context.Context) bool {
	for _, p := range c.peers {
		p.values.reset()
	}
	var measured bool
	for _, id := range c.peerIDs {
		if ctx.Err() != nil {
			break
		}
		info, err := c.client.peerInfo(id)
		if err != nil {
			c.Limit("ntpd:peer-info", 1, time.Hour).Warningf("querying NTP peer %d: %v", id, err)
			continue
		}
		// An association can change address between discoveries. Only publish
		// measurements for addresses in the current inventory.
		if p := c.peers[info["srcadr"]]; p != nil && p.values.read(peerVariables, info) {
			measured = true
		}
	}
	return measured
}
