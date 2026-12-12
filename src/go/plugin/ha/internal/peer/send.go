// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"context"
	"net"

	"github.com/hashicorp/memberlist"
)

// broadcastLoop broadcasts metadata changes and sends the unit list to the alive peers when it changes or a member
// becomes alive. Each send carries the latest list.
func (m *Membership) broadcastLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.metaChanged:
			m.mu.Lock()
			ml := m.ml
			m.mu.Unlock()
			// The broadcast stays queued after the wait ends; the wait only bounds how long this loop blocks.
			if err := ml.UpdateNode(leaveTimeout); err != nil {
				m.log.Debugf("broadcast local state: %v", err)
			}
		case <-m.unitsChanged:
			m.sendUnits(ctx)
		}
	}
}

// sendLeaving tells the alive members that this member leaves. memberlist reports a graceful leave and a failure
// alike, so this notice is what tells them apart. It is best effort: if it is lost, peers show this member failed.
func (m *Membership) sendLeaving(ml *memberlist.Memberlist) {
	msg, err := encodeLeaving(m.cfg.ID)
	if err != nil {
		return
	}
	for _, n := range m.aliveNodes() {
		if err := ml.SendBestEffort(n, msg); err != nil {
			m.log.Debugf("send leaving notice to %s: %v", n.Name, err)
		}
	}
}

// aliveNodes returns the alive members as memberlist nodes.
func (m *Membership) aliveNodes() []*memberlist.Node {
	m.mu.Lock()
	defer m.mu.Unlock()
	var nodes []*memberlist.Node
	for _, r := range m.records {
		if r.state != Alive {
			continue
		}
		host, port, err := net.SplitHostPort(r.address)
		if err != nil {
			continue
		}
		p, err := parsePort(port)
		if err != nil {
			continue
		}
		nodes = append(nodes, &memberlist.Node{
			Name: r.id,
			Addr: net.ParseIP(host),
			Port: uint16(p),
		})
	}
	return nodes
}

func (m *Membership) sendUnits(ctx context.Context) {
	m.mu.Lock()
	ml, units := m.ml, m.units
	m.mu.Unlock()
	for _, n := range m.aliveNodes() {
		if ctx.Err() != nil {
			return
		}
		if err := ml.SendReliable(n, units); err != nil {
			m.log.Debugf("send units to %s: %v", n.Name, err)
		}
	}
}
