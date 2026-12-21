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
	if m.stopped || r == nil || r.state != Alive || r.address != msg.address {
		// The join can finish on the caller before we admit it. A later round will try again.
		return
	}
	if kind == kindIdentityRequest {
		if m.ml == nil {
			return
		}
		// Reply only to an admitted member at its advertised address. Never dial an address from a message.
		to := memberlist.Address{
			Name: r.id,
			Addr: r.address,
		}
		msg.member, msg.address = m.cfg.ID, m.address
		go m.ml.SendToAddress(to, msg.encode(kindIdentityReply))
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
