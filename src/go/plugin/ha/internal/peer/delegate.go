// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"fmt"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/hashicorp/memberlist"
)

// delegate receives memberlist's callbacks. memberlist calls some of them under its own locks, so they never block.
type delegate struct {
	m *Membership
}

func (d *delegate) NodeMeta(limit int) []byte {
	d.m.mu.Lock()
	defer d.m.mu.Unlock()
	if len(d.m.meta) > limit {
		// Unreachable: maxMetaSize is below memberlist's limit.
		return nil
	}
	return slices.Clone(d.m.meta)
}

func (d *delegate) NotifyMsg(b []byte) {
	switch kind := messageKind(b); kind {
	case kindIdentityRequest, kindIdentityReply:
		d.m.receiveIdentity(b, kind)
	case kindLeaving:
		d.m.receiveLeaving(b)
	default:
		d.m.receiveUnits(b)
	}
}

func (d *delegate) GetBroadcasts(int, int) [][]byte { return nil }

func (d *delegate) LocalState(bool) []byte {
	d.m.mu.Lock()
	defer d.m.mu.Unlock()
	return slices.Clone(d.m.units)
}

func (d *delegate) MergeRemoteState(b []byte, _ bool) { d.m.receiveUnits(b) }

func (d *delegate) NotifyJoin(n *memberlist.Node)   { d.m.nodeAlive(n) }
func (d *delegate) NotifyUpdate(n *memberlist.Node) { d.m.nodeAlive(n) }

func (d *delegate) NotifyLeave(n *memberlist.Node) {
	m := d.m
	if n.Name == m.cfg.ID {
		return
	}
	m.mu.Lock()
	if r, ok := m.records[n.Name]; ok {
		state := Failed
		if r.leaving {
			state = Left
		}
		if r.state != state {
			r.state = state
			r.since = m.now()
		}
	}
	m.mu.Unlock()
	notify(m.changes)
}

// NotifyAlive admits a member only when its ID and metadata are valid, so the view never holds a member whose
// advertisement cannot be decoded.
func (d *delegate) NotifyAlive(n *memberlist.Node) error {
	if n.Name == d.m.cfg.ID {
		return nil
	}
	if err := checkID(n.Name); err != nil {
		err = fmt.Errorf("member ID: %w", err)
		d.m.log.Limit("ha-peer-refused", 1, logLimitWindow).Warningf("refused a member at %s: %v", n.Address(), err)
		return err
	}
	if _, err := decodeMeta(n.Meta); err != nil {
		d.m.log.Limit("ha-peer-refused", 1, logLimitWindow).Warningf("refused member %s at %s: %v",
			n.Name, n.Address(), err)
		return err
	}
	return nil
}

func (d *delegate) NotifyConflict(existing, other *memberlist.Node) {
	d.m.log.Limit("ha-peer-conflict:"+existing.Name, 1, logLimitWindow).Warningf(
		"member ID %s is used by %s and %s; each member needs its own Agent ID", existing.Name, existing.Address(),
		other.Address())
}

func (m *Membership) nodeAlive(n *memberlist.Node) {
	if n.Name == m.cfg.ID {
		return
	}
	meta, err := decodeMeta(n.Meta)
	if err != nil {
		// NotifyAlive refused it already; a node memberlist knows from before keeps its last advertisement.
		return
	}
	addr := net.JoinHostPort(n.Addr.String(), strconv.Itoa(int(n.Port)))
	m.mu.Lock()
	previous := m.records[n.Name]
	r := previous
	becameAlive := r == nil || r.state != Alive
	var since time.Time
	if becameAlive || r.meta.Role != meta.Role {
		since = m.now()
	} else {
		since = r.since
	}
	if becameAlive || r.address != addr {
		// A member can return through gossip without answering at any of its old aliases.
		m.admissions++
		r = &record{
			id:        n.Name,
			admission: m.admissions,
		}
		m.records[n.Name] = r
		delete(m.aliases, addr)
	}
	r.since = since
	r.state, r.meta, r.address, r.leaving = Alive, meta, addr, false
	if becameAlive && previous != nil {
		m.verifyReadmission(previous, r)
	}
	// A departed member whose address another member now uses is gone for good.
	for id, other := range m.records {
		if id != n.Name && other.address == addr && other.state != Alive {
			delete(m.records, id)
			delete(m.unitLists, id)
		}
	}
	m.mu.Unlock()
	if becameAlive {
		// A member found through gossip has not exchanged state with this member yet.
		notify(m.unitsChanged)
	}
	notify(m.changes)
}

// receiveLeaving marks a known member as leaving. A notice that arrives after memberlist reported the member
// failed turns it left.
func (m *Membership) receiveLeaving(b []byte) {
	member, err := decodeLeaving(b)
	if err != nil {
		m.log.Limit("ha-peer-leaving", 1, logLimitWindow).Warningf("refused a leaving notice: %v", err)
		return
	}
	m.mu.Lock()
	r, ok := m.records[member]
	changed := ok && r.state == Failed
	if ok {
		r.leaving = true
	}
	if changed {
		r.state = Left
		r.since = m.now()
	}
	m.mu.Unlock()
	if changed {
		notify(m.changes)
	}
}

// receiveUnits stores a member's unit list unless the list held for the member is newer: one from the same runtime
// with a higher sequence. Lists arrive by message and by state exchange, over streams handled concurrently, so an
// older list can arrive after a newer one; a list from another runtime of the member is newer, as the member restarted.
// A list from a member not known yet is kept for when it is: memberlist can deliver it before it reports the member.
func (m *Membership) receiveUnits(b []byte) {
	if len(b) == 0 {
		return
	}
	l, err := decodeUnitList(b)
	if err != nil {
		m.log.Limit("ha-peer-units", 1, logLimitWindow).Warningf("refused a unit list: %v", err)
		return
	}
	if l.Member == m.cfg.ID {
		return
	}
	m.mu.Lock()
	held, ok := m.unitLists[l.Member]
	if ok && held.incarnation == l.Incarnation && held.sequence > l.Sequence {
		m.mu.Unlock()
		return
	}
	m.unitLists[l.Member] = receivedUnits{
		incarnation: l.Incarnation,
		sequence:    l.Sequence,
		units:       l.Units,
		nodes:       l.Nodes,
		at:          m.now(),
	}
	_, known := m.records[l.Member]
	m.mu.Unlock()
	if known {
		notify(m.changes)
	}
}
