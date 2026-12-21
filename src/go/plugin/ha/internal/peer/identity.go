// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"crypto/rand"
	"time"

	"github.com/hashicorp/memberlist"
)

// An alternate address can still name a departed member while a new identity request is outstanding.
// Only a live member suppresses rejoins. Each request replaces the previous token for this address.
type addressAlias struct {
	member     *record
	token      [16]byte
	admissions uint64
	expires    time.Time
	sending    bool
}

// Join returns a count. Its state callback carries the sender's ID but no dial address, and other
// joins run concurrently. Ask the same TCP endpoint to identify itself with a single-use token.
func (m *Membership) verifyAddress(addr string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped || m.aliveAt(addr) {
		return
	}
	a := m.aliases[addr]
	if a == nil {
		a = &addressAlias{}
		m.aliases[addr] = a
	}
	m.requestIdentity(addr, a)
}

// Finish both sides of verification when a member returns, without waiting for the next join round.
// The old record only tells us where to ask. It cannot prove who answers there now. The caller holds mu.
func (m *Membership) verifyReadmission(previous, current *record) {
	if m.stopped || m.ml == nil {
		return
	}
	if req := previous.identityRequest; req != nil && req.address == current.address {
		m.replyIdentity(current, *req)
	}
	// DNS can drop an address before the current round prunes its aliases.
	for _, addrs := range m.resolved {
		for _, addr := range addrs {
			a := m.aliases[addr]
			if a == nil || a.member != previous {
				continue
			}
			// A send still in flight belongs to the old admission and cannot prove the new one.
			a = &addressAlias{}
			m.aliases[addr] = a
			m.requestIdentity(addr, a)
		}
	}
}

// The caller holds mu.
func (m *Membership) requestIdentity(addr string, a *addressAlias) {
	if a.sending {
		return
	}
	rand.Read(a.token[:])
	a.admissions = m.admissions
	a.expires = m.now().Add(m.cfg.FailureTimeout)
	a.sending = true
	msg := identityMessage{
		token:   a.token,
		via:     addr,
		member:  m.cfg.ID,
		address: m.address,
	}

	// A second TCP dial must not delay the next rejoin round.
	go m.sendIdentityRequest(m.ml, a, msg)
}

func (m *Membership) sendIdentityRequest(ml *memberlist.Memberlist, a *addressAlias, msg identityMessage) {
	ip, port, err := splitIPPort(msg.via)
	if err == nil {
		to := &memberlist.Node{
			Addr: ip,
			Port: uint16(port),
		}
		err = ml.SendReliable(to, msg.encode(kindIdentityRequest))
	}
	m.mu.Lock()
	a.sending = false
	m.mu.Unlock()
	if err != nil {
		m.log.Limit("ha-peer-identify:"+msg.via, 1, logLimitWindow).Debugf("identify peer at %s: %v", msg.via, err)
	}
}

func (m *Membership) receiveIdentity(b []byte, kind byte) {
	msg, err := decodeIdentity(b, kind)
	if err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.records[msg.member]
	if m.stopped || r == nil || r.address != msg.address {
		return
	}
	if r.state != Alive {
		if kind == kindIdentityRequest {
			// Keep only the latest request on the departed record. The sender checks token expiry.
			r.identityRequest = &msg
		}
		return
	}
	if kind == kindIdentityRequest {
		m.replyIdentity(r, msg)
		return
	}
	a := m.aliases[msg.via]
	if a == nil || a.token != msg.token || !m.now().Before(a.expires) {
		return
	}
	a.expires = time.Time{}
	// A delayed reply cannot bind a new admission of the same ID. A new exact claimant drops the alias.
	if r.admission <= a.admissions {
		a.member = r
		notify(m.changes)
	}
}

// Reply only to an admitted member at its advertised address. The caller holds mu.
func (m *Membership) replyIdentity(r *record, msg identityMessage) {
	if m.ml == nil {
		return
	}
	to := memberlist.Address{
		Name: r.id,
		Addr: r.address,
	}
	msg.member, msg.address = m.cfg.ID, m.address
	go m.ml.SendToAddress(to, msg.encode(kindIdentityReply))
}

// A record lasts for one admission, including the time it remains visible as failed or left.
// The caller holds mu.
func (m *Membership) aliasAt(addr string) *record {
	if a := m.aliases[addr]; a != nil && a.member != nil && m.records[a.member.id] == a.member {
		return a.member
	}
	return nil
}

// Prune once per round, after all lookups. Another name may still resolve to an address that one name dropped.
func (m *Membership) pruneAliases() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.aliases) == 0 {
		return
	}
	current := make(map[string]bool)
	for _, addrs := range m.resolved {
		for _, addr := range addrs {
			current[addr] = true
		}
	}
	now := m.now()
	for addr, a := range m.aliases {
		if !current[addr] || (!a.sending && !now.Before(a.expires) && m.aliasAt(addr) == nil) {
			delete(m.aliases, addr)
		}
	}
}
