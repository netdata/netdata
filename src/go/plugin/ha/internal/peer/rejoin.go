// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"context"
	"net"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/hashicorp/memberlist"
)

// rejoinLoop joins every configured peer that is not a known alive member, at start and then once per failure
// timeout. memberlist itself stops contacting a failed member after a while, so this loop is what heals a
// partition. Each round also forgets the members that departed long enough ago.
func (m *Membership) rejoinLoop(ctx context.Context) {
	ticker := time.NewTicker(m.cfg.FailureTimeout)
	defer ticker.Stop()
	for {
		m.forgetDeparted()
		m.rejoin(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// rejoin joins every configured peer that is not alive, every peer and every address of it at once, so a round lasts
// at most three failure timeouts however many peers do not answer: looking up a name, connecting and exchanging
// state each take at most one.
func (m *Membership) rejoin(ctx context.Context) {
	var wg sync.WaitGroup
	for _, entry := range m.cfg.Peers {
		wg.Go(func() { m.rejoinPeer(ctx, entry) })
	}
	wg.Wait()
	m.pruneAliases()
}

func (m *Membership) rejoinPeer(ctx context.Context, entry string) {
	if ctx.Err() != nil {
		return
	}
	addr, err := m.cfg.peerAddress(entry)
	if err != nil {
		return
	}
	lookup := m.cfg.lookup
	if lookup == nil {
		lookup = resolve
	}
	addrs, err := lookup(ctx, addr, m.cfg.FailureTimeout)
	if err != nil {
		m.log.Limit("ha-peer-resolve:"+entry, 1, logLimitWindow).Warningf("resolve peer %s: %v", entry, err)
		m.mu.Lock()
		// A failed first lookup still completes the entry's lookup: it matches nothing until one succeeds. A failed
		// later lookup keeps the previous addresses.
		if _, ok := m.resolved[entry]; !ok {
			m.resolved[entry] = nil
		}
		m.mu.Unlock()
		notify(m.changes)
		return
	}
	m.mu.Lock()
	prev, lookedUp := m.resolved[entry]
	changed := !lookedUp || !slices.Equal(prev, addrs)
	m.resolved[entry] = addrs
	// Each address on its own: a name of several members, this one included, still joins the others.
	targets := slices.DeleteFunc(slices.Clone(addrs), func(a string) bool {
		return m.self[a] || m.aliveAt(a)
	})
	ml := m.ml
	m.mu.Unlock()
	if len(targets) == 0 {
		// The view of the entry changes with its addresses even when no join follows: they may be this member's
		// own or those of a member already alive.
		if changed {
			notify(m.changes)
		}
		return
	}
	// Join the addresses all at once: given the name, memberlist would look it up again, without a timeout, and try
	// its addresses one after another.
	var wg sync.WaitGroup
	for _, a := range targets {
		wg.Go(func() {
			if joined, err := ml.Join([]string{a}); err != nil {
				m.log.Limit("ha-peer-join:"+a, 1, logLimitWindow).Debugf("join peer %s at %s: %v", entry, a, err)
			} else if joined > 0 {
				m.verifyAddress(a)
			}
		})
	}
	wg.Wait()
	notify(m.changes)
}

// forgetDeparted drops the members that failed or left longer ago than memberlist keeps a dead node
// (GossipToTheDeadTime), so the view holds the members memberlist knows: a departed member nobody configured leaves
// the view, and a configured peer is shown by its address as failed. It runs between rejoin rounds, so a departed
// member is listed longer by up to three failure timeouts.
func (m *Membership) forgetDeparted() {
	after := m.cfg.forgetAfter
	if after == 0 {
		after = gossipToTheDeadTime
	}
	now := m.now()
	m.mu.Lock()
	var forgot bool
	for id, r := range m.records {
		if r.state != Alive && now.Sub(r.since) >= after {
			delete(m.records, id)
			delete(m.unitLists, id)
			forgot = true
		}
	}
	// The list of a member that never became known goes after as long; it shows in no view.
	for id, l := range m.unitLists {
		if _, known := m.records[id]; !known && now.Sub(l.at) >= after {
			delete(m.unitLists, id)
		}
	}
	m.mu.Unlock()
	if forgot {
		notify(m.changes)
	}
}

// aliveAt reports whether an alive member has the address. The caller holds mu.
func (m *Membership) aliveAt(addr string) bool {
	if r := m.aliasAt(addr); r != nil && r.state == Alive {
		return true
	}
	for _, r := range m.records {
		if r.address == addr && r.state == Alive {
			return true
		}
	}
	return false
}

// selfAddresses returns the ip:port addresses that reach this member: its advertised address and, for a wildcard
// listener, every local interface address on its port.
func selfAddresses(local *memberlist.Node, listen string) map[string]bool {
	self := make(map[string]bool)
	port := strconv.Itoa(int(local.Port))
	self[net.JoinHostPort(local.Addr.String(), port)] = true
	ip, listenPort, err := splitIPPort(listen)
	if err != nil {
		return self
	}
	lp := strconv.Itoa(listenPort)
	if !ip.IsUnspecified() {
		self[net.JoinHostPort(ip.String(), lp)] = true
		return self
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return self
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			self[net.JoinHostPort(n.IP.String(), lp)] = true
		}
	}
	return self
}

func resolve(ctx context.Context, hostPort string, timeout time.Duration) ([]string, error) {
	host, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip != nil {
		return []string{net.JoinHostPort(ip.String(), port)}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	addrs := make([]string, 0, len(ips))
	for _, ip := range ips {
		addrs = append(addrs, net.JoinHostPort(ip.String(), port))
	}
	return addrs, nil
}
