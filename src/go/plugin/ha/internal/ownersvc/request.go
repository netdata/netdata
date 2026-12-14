// SPDX-License-Identifier: GPL-3.0-or-later

package ownersvc

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer"
)

// HandleOwnership applies leases and reads the latest published decisions under one lock.
// Waiting for a group here would stall every subsequent request in the consumer's renewal cycle.
func (s *Service) HandleOwnership(req *ownership.Request) (ownership.Reply, bool) {
	statuses := make([]ownership.Status, len(req.Items))
	s.mu.Lock()
	a := admission{now: s.now(), consumer: req.ConsumerID}
	for i, item := range req.Items {
		statuses[i] = s.admitLocked(&a, item)
	}
	s.mu.Unlock()

	for _, notify := range a.notify {
		notify()
	}
	return ownership.Reply{
		ProviderInstance: s.instance,
		Lease:            s.leaseTerm,
		Renew:            s.renewEvery,
		Statuses:         statuses,
	}, true
}

// admission is what one request carries from item to item while the service admits them.
type admission struct {
	now      time.Time
	consumer uint64
	// At most one wake per affected group, after dropping the service lock.
	notify map[*groupEntry]func()
}

func (a *admission) changed(g *groupEntry) {
	if g.notify == nil {
		return
	}
	if a.notify == nil {
		a.notify = make(map[*groupEntry]func())
	}
	a.notify[g] = g.notify
}

// admitLocked applies items in request order. A new membership must wait for
// a decision based on a snapshot that includes it, even if the ID was reused.
func (s *Service) admitLocked(a *admission, item ownership.Item) ownership.Status {
	key := leaseKey{consumer: a.consumer, spelling: item.Unit.Group, unit: item.Unit.ID}
	l := s.leases[key]
	if item.Release {
		if l != nil {
			s.dropAndMarkLocked(a, key, l)
		}
		return ownership.StatusReleased
	}
	// The member's unit list goes to its peers, so a unit the list cannot carry is refused rather than held.
	if !ownership.ValidUnitID(item.Unit.ID) || peer.CheckUnitID(item.Unit.ID) != nil {
		return ownership.StatusInvalidUnit
	}
	group, status := s.resolveLocked(item.Unit.Group, a.now)
	if l != nil && (l.group != group || !a.now.Before(l.expires)) {
		// A changed route or expired lease ends the old membership if this was its last holder.
		s.dropAndMarkLocked(a, key, l)
		l = nil
	}
	if group == "" {
		return status
	}
	g := s.groups[group]
	// The runtime may not have processed its expiry timer yet. A joining
	// consumer must not inherit a decision from holders that have all left.
	if l == nil && !g.nextExpiry.IsZero() && !a.now.Before(g.nextExpiry) {
		s.expireLocked(a, group)
	}
	if l == nil && g.units[key.unit].leases == 0 && len(g.units) >= peer.MaxUnits {
		s.log.Limit("ha-ownership-limit:"+group, 1, time.Minute).Warningf(
			"group %s holds %d units, the most a group can: unit %s is refused", group, peer.MaxUnits, item.Unit.ID)
		return ownership.StatusInvalidUnit
	}
	s.renewLocked(a, key, l, group, item)
	if g.published >= g.units[key.unit].since {
		if status, ok := g.answers[key.unit]; ok {
			return status
		}
	}
	return ownership.StatusPending
}

// resolveLocked routes a group spelling. It returns the group, or empty with the answer for a unit that cannot be
// routed now: PENDING within undecidedGrace of the process start, NO_GROUP after. A group whose runtime stopped
// within undecidedGrace is routed, so its leases stay and its consumers are answered PENDING.
func (s *Service) resolveLocked(spelling string, now time.Time) (string, ownership.Status) {
	if spelling != "" {
		if g := s.groups[spelling]; g != nil && (g.token != 0 || s.recentlyStopped(g, now)) {
			return spelling, 0
		}
	} else {
		// The empty spelling names the only group: the only running one or, while none runs, the only one that
		// stopped recently.
		var running, stopped []string
		for name, g := range s.groups {
			switch {
			case g.token != 0:
				running = append(running, name)
			case s.recentlyStopped(g, now):
				stopped = append(stopped, name)
			}
		}
		switch {
		case len(running) == 1:
			return running[0], 0
		case len(running) > 1:
			return "", ownership.StatusNoGroup
		case len(stopped) == 1:
			return stopped[0], 0
		case len(stopped) > 1:
			return "", ownership.StatusNoGroup
		}
	}
	if now.Sub(s.start) < undecidedGrace {
		return "", ownership.StatusPending
	}
	return "", ownership.StatusNoGroup
}

// expireLocked scans at most once per group in an admission. Every surviving
// lease, including those added by this request, expires after a.now.
func (s *Service) expireLocked(a *admission, group string) {
	var next time.Time
	for key, l := range s.leases {
		if l.group != group {
			continue
		}
		if !a.now.Before(l.expires) {
			s.dropAndMarkLocked(a, key, l)
		} else if next.IsZero() || l.expires.Before(next) {
			next = l.expires
		}
	}
	s.groups[group].nextExpiry = next
}

func (s *Service) renewLocked(a *admission, key leaseKey, l *lease, group string, item ownership.Item) {
	g := s.groups[group]
	node := peer.NodeID(item.Unit.NodeID)
	// Local labels feed ha-status without changing the ownership version.
	if l == nil || l.module != item.Unit.Module || l.job != item.Unit.Job {
		a.changed(g)
	}
	if l == nil {
		l = &lease{group: group}
		s.leases[key] = l
		if g.nextExpiry.IsZero() {
			g.nextExpiry = a.now.Add(s.leaseTerm)
		}
		m := g.units[key.unit]
		if m.leases == 0 {
			g.version++
			m.since = g.version
			l.node = node
		}
		m.leases++
		g.units[key.unit] = m
	}
	if node != l.node {
		g.version++
		a.changed(g)
		l.node = node
	}
	l.module, l.job = item.Unit.Module, item.Unit.Job
	l.renewed = a.now
	l.expires = a.now.Add(s.leaseTerm)
}

func (s *Service) dropAndMarkLocked(a *admission, key leaseKey, l *lease) {
	s.dropLocked(key, l)
	// Even a shared unit can lose the holder supplying its labels or node.
	a.changed(s.groups[l.group])
}

func (s *Service) dropLocked(key leaseKey, l *lease) {
	delete(s.leases, key)
	g := s.groups[l.group]
	m := g.units[key.unit]
	m.leases--
	if m.leases > 0 {
		g.units[key.unit] = m
		return
	}
	delete(g.units, key.unit)
	g.version++
}
