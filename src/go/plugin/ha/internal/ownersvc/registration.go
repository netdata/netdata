// SPDX-License-Identifier: GPL-3.0-or-later

package ownersvc

import (
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer"
)

// Register adds a running runtime of group, replacing an earlier one. notify is called, from a request's
// goroutine, when the group's unit list or nodes change; it must not block. The runtime then reads its units,
// decides and publishes. A replaced registration's calls leave its successor in place.
func (s *Service) Register(group string, notify func()) *Registration {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextToken++
	g := s.groupLocked(group)
	g.token = s.nextToken
	g.notify = notify
	g.stopped = time.Time{}
	select {
	case <-s.wanted:
	default:
		close(s.wanted)
	}
	return &Registration{svc: s, group: group, token: s.nextToken}
}

// Registration is one running runtime's entry in the service.
type Registration struct {
	svc   *Service
	group string
	token uint64
	once  sync.Once
}

// Unit is one unit of the group on this member, as its local consumers hold it.
type Unit struct {
	ID string
	// Consumers is the number of live leases: consumers and group spellings.
	Consumers int
	// Module and Job label the unit's job, from the latest renewal.
	Module string
	Job    string
	// Node is the node of the latest renewal that reported one; zero while none did.
	Node peer.NodeID
}

// Units is the group's unit list on this member at one moment.
type Units struct {
	// Version identifies the list; the runtime publishes its answers with it.
	Version uint64
	// Units is sorted by ID.
	Units []Unit
	// NextExpiry is when the earliest live lease ends unless renewed; zero without leases.
	NextExpiry time.Time
}

// IDs returns the unit identifiers.
func (u Units) IDs() []string {
	ids := make([]string, len(u.Units))
	for i, unit := range u.Units {
		ids[i] = unit.ID
	}
	return ids
}

// Units expires the group's ended leases and returns its unit list at now.
func (r *Registration) Units(now time.Time) Units {
	s := r.svc
	s.mu.Lock()
	defer s.mu.Unlock()
	type acc struct {
		unit                      Unit
		labelRenewed, nodeRenewed time.Time
		hasLabel, hasNode         bool
	}
	units := make(map[string]*acc)
	var next time.Time
	for key, l := range s.leases {
		if l.group != r.group {
			continue
		}
		if !now.Before(l.expires) {
			s.dropLocked(key, l)
			continue
		}
		if next.IsZero() || l.expires.Before(next) {
			next = l.expires
		}
		a := units[key.unit]
		if a == nil {
			a = &acc{unit: Unit{ID: key.unit}}
			units[key.unit] = a
		}
		a.unit.Consumers++
		// The latest renewal labels the unit; of equal renewals the smaller value wins, so the result does not
		// depend on map order.
		label := l.module + "\x00" + l.job
		if !a.hasLabel || l.renewed.After(a.labelRenewed) ||
			(l.renewed.Equal(a.labelRenewed) && label < a.unit.Module+"\x00"+a.unit.Job) {
			a.hasLabel, a.labelRenewed = true, l.renewed
			a.unit.Module, a.unit.Job = l.module, l.job
		}
		if l.node != (peer.NodeID{}) && (!a.hasNode || l.renewed.After(a.nodeRenewed) ||
			(l.renewed.Equal(a.nodeRenewed) && string(l.node[:]) < string(a.unit.Node[:]))) {
			a.hasNode, a.nodeRenewed = true, l.renewed
			a.unit.Node = l.node
		}
	}
	out := Units{
		Version:    s.groupLocked(r.group).version,
		NextExpiry: next,
		Units:      make([]Unit, 0, len(units)),
	}
	for _, id := range slices.Sorted(maps.Keys(units)) {
		out.Units = append(out.Units, units[id].unit)
	}
	return out
}

// Publish records the runtime's answers for the unit list of version. Every local consumer of a unit gets the same
// answer until the next publication; a unit without an answer is answered PENDING. The service keeps answers.
func (r *Registration) Publish(version uint64, answers map[string]ownership.Status) {
	s := r.svc
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.groups[r.group]
	if g == nil || g.token != r.token {
		return
	}
	g.published = max(g.published, version)
	g.answers = answers
	g.wake()
}

// Close removes the registration. Consumers of the group are answered PENDING for undecidedGrace, so a runtime
// replacement does not turn them to collect; the leases stay.
func (r *Registration) Close() {
	r.once.Do(func() {
		s := r.svc
		s.mu.Lock()
		defer s.mu.Unlock()
		g := s.groups[r.group]
		if g == nil || g.token != r.token {
			return
		}
		g.token = 0
		g.notify = nil
		g.stopped = s.now()
		g.answers = make(map[string]ownership.Status)
		g.wake()
	})
}

func (g *groupEntry) wake() {
	close(g.decided)
	g.decided = make(chan struct{})
}
