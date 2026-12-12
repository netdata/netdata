// SPDX-License-Identifier: GPL-3.0-or-later

package decision

import (
	"errors"
	"maps"
	"time"
)

// Snapshot is the decision state of a member whose runtime stopped, kept so that the next runtime of the same member
// in the same process continues where it stopped instead of starting pending. It is opaque to the caller.
type Snapshot struct {
	self     string
	holdDown time.Duration
	taken    time.Time

	role       Role
	held       bool
	epoch      uint64
	maxSeen    uint64
	collecting map[string]bool
}

// Snapshot returns the core's state at now, for a successor runtime of this member. The caller takes it after its
// last evaluation, before it tells its peers that it stops.
func (c *Core) Snapshot(now time.Time) Snapshot {
	return Snapshot{
		self:       c.cfg.Self,
		holdDown:   c.cfg.HoldDown,
		taken:      now,
		role:       c.role,
		held:       c.held,
		epoch:      c.epoch,
		maxSeen:    c.maxSeen,
		collecting: maps.Clone(c.collecting),
	}
}

// Epoch returns the takeover epoch the snapshot holds.
func (s Snapshot) Epoch() uint64 {
	return s.epoch
}

// carryOverLifetime is how long a snapshot stays resumable: half the shorter of the hold-down it was taken with and
// the successor's hold-down. Peers start their hold-down no earlier than they see the member stop, so a member that
// resumes within this lifetime has at least half a hold-down to rejoin and advertise its state before any peer can
// take over.
func carryOverLifetime(s Snapshot, cfg Config) time.Duration {
	return min(s.holdDown, cfg.HoldDown) / 2
}

// Resumes reports whether FromSnapshot at now continues the snapshot's role, that is, whether now is within the
// carry-over lifetime.
func Resumes(s Snapshot, cfg Config, now time.Time) bool {
	return now.Sub(s.taken) < carryOverLifetime(s, cfg)
}

// FromSnapshot returns the core of a member that continues from a snapshot of its previous runtime at now.
//
// Within the carry-over lifetime, the member continues in the snapshot's state, with its epochs and claims: an active
// member stays active with the same epoch. A pending member waits a full hold-down from now, as its first evaluation
// comes before it sees any peer. After the lifetime, the member starts pending as New does, with the snapshot's
// epochs but no claims. A forced standby carries over in both cases: it is an operator's hold, not decision state.
// Units are the caller's: it sets them before the first evaluation. The snapshot MUST belong to the same member.
func FromSnapshot(cfg Config, s Snapshot, now time.Time) (*Core, error) {
	if s.self != cfg.Self {
		return nil, errors.New("decision: snapshot belongs to another member")
	}
	c, err := New(cfg, s.epoch, now)
	if err != nil {
		return nil, err
	}
	c.maxSeen = max(s.maxSeen, s.epoch)
	c.held = s.held
	if !Resumes(s, cfg, now) {
		return c, nil
	}
	c.role = s.role
	maps.Copy(c.collecting, s.collecting)
	return c, nil
}
