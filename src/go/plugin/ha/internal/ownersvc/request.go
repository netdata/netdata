// SPDX-License-Identifier: GPL-3.0-or-later

package ownersvc

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer"
)

// HandleOwnership implements ownership.Provider.
func (s *Service) HandleOwnership(req *ownership.Request) (ownership.Reply, bool) {
	statuses := make([]ownership.Status, len(req.Items))
	// routed holds the group of every renewal routed to one; its answer is read after the group decides.
	routed := make([]string, len(req.Items))
	// changed holds the version each changed group must decide with before this request is answered.
	changed := make(map[string]uint64)
	// expired holds the groups whose ended leases this request already dropped: a full group is scanned once per
	// request, however many of its items are over the limit.
	var expired map[string]bool

	s.mu.Lock()
	now := s.now()
	for i, item := range req.Items {
		key := leaseKey{consumer: req.ConsumerID, spelling: item.Unit.Group, unit: item.Unit.ID}
		h := s.leases[key]
		if item.Release {
			if h != nil {
				s.dropAndMarkLocked(key, h, changed)
			}
			statuses[i] = ownership.StatusReleased
			continue
		}
		// The member's unit list goes to its peers, so a unit the list cannot carry is refused rather than held.
		if !ownership.ValidUnitID(item.Unit.ID) || peer.CheckUnitID(item.Unit.ID) != nil {
			statuses[i] = ownership.StatusInvalidUnit
			continue
		}
		group, status := s.resolveLocked(item.Unit.Group, now)
		if h != nil && h.group != group {
			// The spelling no longer routes to the lease's group: the empty spelling resolved anew, or the group
			// is gone.
			s.dropAndMarkLocked(key, h, changed)
			h = nil
		}
		if group == "" {
			statuses[i] = status
			continue
		}
		if g := s.groups[group]; h == nil && g.leasesPerUnit[key.unit] == 0 && len(g.leasesPerUnit) >= peer.MaxUnits {
			if !expired[group] {
				if expired == nil {
					expired = make(map[string]bool)
				}
				expired[group] = true
				s.expireLocked(group, now, changed)
			}
			if len(g.leasesPerUnit) >= peer.MaxUnits {
				s.log.Limit("ha-ownership-limit:"+group, 1, time.Minute).Warningf(
					"group %s holds %d units, the most a group can: unit %s is refused", group, peer.MaxUnits, item.Unit.ID)
				statuses[i] = ownership.StatusInvalidUnit
				continue
			}
		}
		if s.renewLocked(key, h, group, item, now) {
			changed[group] = s.groups[group].version
		}
		routed[i] = group
	}
	notify := s.notifiersLocked(changed)
	s.mu.Unlock()

	for _, fn := range notify {
		fn()
	}
	s.awaitDecisions(changed)

	s.mu.Lock()
	for i, group := range routed {
		if group == "" {
			continue
		}
		statuses[i] = ownership.StatusPending
		if g := s.groups[group]; g != nil && g.token != 0 {
			if st, ok := g.answers[req.Items[i].Unit.ID]; ok {
				statuses[i] = st
			}
		}
	}
	s.mu.Unlock()

	return ownership.Reply{
		ProviderInstance: s.instance,
		Lease:            s.leaseTerm,
		Renew:            s.renewEvery,
		Statuses:         statuses,
	}, true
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

// expireLocked drops the group's leases that ended, which otherwise stay until its runtime reads its units.
// It scans every lease of the service.
func (s *Service) expireLocked(group string, now time.Time, changed map[string]uint64) {
	for key, h := range s.leases {
		if h.group == group && !now.Before(h.expires) {
			s.dropAndMarkLocked(key, h, changed)
		}
	}
}

// renewLocked starts or renews a lease of group and reports whether the group's unit list or nodes changed.
func (s *Service) renewLocked(key leaseKey, h *lease, group string, item ownership.Item, now time.Time) bool {
	g := s.groupLocked(group)
	changed := false
	if h == nil {
		h = &lease{group: group}
		s.leases[key] = h
		g.leasesPerUnit[key.unit]++
		changed = g.leasesPerUnit[key.unit] == 1
	}
	node := peer.NodeID(item.Unit.NodeID)
	changed = changed || node != h.node
	h.module, h.job = item.Unit.Module, item.Unit.Job
	h.node = node
	h.renewed = now
	h.expires = now.Add(s.leaseTerm)
	if changed {
		g.version++
	}
	return changed
}

// dropAndMarkLocked removes a lease and, when its unit left the group, records the group as changed.
func (s *Service) dropAndMarkLocked(key leaseKey, h *lease, changed map[string]uint64) {
	if s.dropLocked(key, h) {
		changed[h.group] = s.groups[h.group].version
	}
}

// dropLocked removes a lease and reports whether its unit left the group.
func (s *Service) dropLocked(key leaseKey, h *lease) bool {
	delete(s.leases, key)
	g := s.groups[h.group]
	g.leasesPerUnit[key.unit]--
	if g.leasesPerUnit[key.unit] > 0 {
		return false
	}
	delete(g.leasesPerUnit, key.unit)
	g.version++
	return true
}

// notifiersLocked returns the notifications of the changed groups that have a running runtime; groups without one
// are dropped from changed, as nobody decides for them.
func (s *Service) notifiersLocked(changed map[string]uint64) []func() {
	var notify []func()
	for name := range changed {
		g := s.groups[name]
		if g.token == 0 {
			delete(changed, name)
			continue
		}
		if g.notify != nil {
			notify = append(notify, g.notify)
		}
	}
	return notify
}

// awaitDecisions waits, at most answerWait, until every changed group has published a decision at least as new as
// its change, or its runtime stopped.
func (s *Service) awaitDecisions(changed map[string]uint64) {
	if len(changed) == 0 {
		return
	}
	timeout := time.NewTimer(answerWait)
	defer timeout.Stop()
	for {
		s.mu.Lock()
		var wait <-chan struct{}
		for name, version := range changed {
			if g := s.groups[name]; g != nil && g.token != 0 && g.published < version {
				wait = g.decided
				break
			}
		}
		s.mu.Unlock()
		if wait == nil {
			return
		}
		select {
		case <-wait:
		case <-timeout.C:
			return
		}
	}
}
