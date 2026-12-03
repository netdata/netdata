// SPDX-License-Identifier: GPL-3.0-or-later

package decision

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"time"
)

// Core decides for one member of one group. It is not safe for concurrent use; the caller serializes calls.
type Core struct {
	cfg Config

	state State
	// epoch is this member's takeover epoch: the epoch at which it last became active.
	epoch uint64
	// maxSeen is the highest epoch this member has seen since it started, its own included.
	maxSeen uint64
	// noActiveSince is when the member last started to see no active member. Meaningful in StatePending.
	noActiveSince time.Time
	// epochChanged is set when epoch changes and cleared by the next decision.
	epochChanged bool
	// promote is a handover request applied by the next evaluation.
	promote bool

	// leases maps a unit to the time of its last local renewal.
	leases map[string]time.Time
	// collecting holds the units this member owned by its previous decision: what it advertised as collected.
	collecting map[string]bool
}

// New returns the core of one member that starts at now with its persisted takeover epoch. The member starts
// pending: it owns nothing until it sees an active member or takes over.
func New(cfg Config, epoch uint64, now time.Time) (*Core, error) {
	if cfg.Self == "" {
		return nil, errors.New("decision: member identity is empty")
	}
	if cfg.HoldDown <= 0 {
		return nil, errors.New("decision: hold-down must be positive")
	}
	if cfg.LeaseTTL <= 0 {
		return nil, errors.New("decision: lease duration must be positive")
	}
	return &Core{
		cfg:           cfg,
		state:         StatePending,
		epoch:         epoch,
		maxSeen:       epoch,
		noActiveSince: now,
		leases:        make(map[string]time.Time),
		collecting:    make(map[string]bool),
	}, nil
}

// Lease records that a local consumer asked about the unit at now. The unit stays in this member's list until the
// lease expires without renewal. An empty unit is ignored.
func (c *Core) Lease(unit string, now time.Time) {
	if unit == "" {
		return
	}
	if prev, ok := c.leases[unit]; !ok || now.After(prev) {
		c.leases[unit] = now
	}
}

// Promote requests that this member become active, for an operator handover. The next evaluation applies it with an
// epoch above every epoch the member has seen, so the previous active member steps down when it sees this one. It
// has no effect on an active member.
func (c *Core) Promote() {
	c.promote = true
}

// Evaluate decides with the peers this member sees now. Peers carry what each one last advertised; entries with an
// empty ID or this member's ID are ignored, and of two entries with one ID the first-ranked is used, the more
// advanced state (active, then standby, then pending) breaking a tie.
func (c *Core) Evaluate(now time.Time, peers []Member) Decision {
	c.expireLeases(now)
	view := c.normalize(peers)
	for _, p := range view {
		c.maxSeen = max(c.maxSeen, p.Epoch)
	}

	c.updateState(now, view)

	// This member takes part in the decision with the claims of its previous decision, as its peers do.
	self := Member{
		ID:    c.cfg.Self,
		State: c.state,
		Epoch: c.epoch,
	}
	for _, id := range slices.Sorted(maps.Keys(c.leases)) {
		self.Units = append(self.Units, HeldUnit{
			ID:         id,
			Collecting: c.collecting[id],
		})
	}
	members := append(view, self)

	actives := activeMembers(members)
	d := Decision{
		Self:           self,
		PersistEpoch:   c.epochChanged,
		ActiveMembers:  actives,
		Units:          decideUnits(members, actives),
		NextEvaluation: c.nextEvaluation(now),
	}
	if len(actives) > 0 {
		d.Active = actives[0]
	}

	// The advertisement follows the new decision.
	clear(c.collecting)
	for i, u := range d.Self.Units {
		owns := d.Owns(u.ID)
		d.Self.Units[i].Collecting = owns
		if owns {
			c.collecting[u.ID] = true
		}
	}
	c.epochChanged = false
	return d
}

func (c *Core) expireLeases(now time.Time) {
	maps.DeleteFunc(c.leases, func(_ string, renewed time.Time) bool {
		return !now.Before(renewed.Add(c.cfg.LeaseTTL))
	})
}

// normalize drops invalid entries and keeps one entry per peer, sorted by ID.
func (c *Core) normalize(peers []Member) []Member {
	view := make([]Member, 0, len(peers)+1)
	for _, p := range peers {
		if p.ID != "" && p.ID != c.cfg.Self {
			view = append(view, p)
		}
	}
	slices.SortStableFunc(view, func(a, b Member) int {
		if r := cmp.Compare(a.ID, b.ID); r != 0 {
			return r
		}
		if r := compareRank(a, b); r != 0 {
			return r
		}
		return cmp.Compare(b.State, a.State)
	})
	return slices.CompactFunc(view, func(a, b Member) bool { return a.ID == b.ID })
}

func (c *Core) updateState(now time.Time, view []Member) {
	selfRank := Member{
		ID:    c.cfg.Self,
		Epoch: c.epoch,
	}
	activePeer, hasActivePeer := firstRanked(view, func(m Member) bool { return m.State == StateActive })

	switch {
	case c.promote && c.state != StateActive:
		c.takeOver()
	case c.state == StateActive:
		if hasActivePeer && compareRank(activePeer, selfRank) < 0 {
			c.state = StateStandby
		}
	case hasActivePeer:
		c.state = StateStandby
	default:
		if c.state != StatePending {
			c.state = StatePending
			c.noActiveSince = now
		}
		waited := now.Sub(c.noActiveSince)
		// Only a pending peer may take over in this member's place; a standby peer sees an active member this
		// member does not.
		first := !slices.ContainsFunc(view, func(m Member) bool {
			return m.State == StatePending && compareRank(m, selfRank) < 0
		})
		if waited >= 2*c.cfg.HoldDown || (waited >= c.cfg.HoldDown && first) {
			c.takeOver()
		}
	}
	c.promote = false
}

func (c *Core) takeOver() {
	c.epoch = max(c.epoch, c.maxSeen) + 1
	c.maxSeen = c.epoch
	c.epochChanged = true
	c.state = StateActive
}

// holder is a member that has a unit, with its claim on it.
type holder struct {
	member     Member
	collecting bool
}

// decideUnits builds the candidates and owner of every unit known to this member or a visible peer.
func decideUnits(members []Member, actives []string) []Unit {
	holders := make(map[string][]holder)
	for _, m := range members {
		for _, u := range m.Units {
			if u.ID == "" {
				continue
			}
			// Members are visited one at a time, so a unit repeated in one list shows up as a repeated last holder.
			hs := holders[u.ID]
			if last := len(hs) - 1; last >= 0 && hs[last].member.ID == m.ID {
				hs[last].collecting = hs[last].collecting || u.Collecting
				continue
			}
			holders[u.ID] = append(hs, holder{
				member:     m,
				collecting: u.Collecting,
			})
		}
	}

	var active string
	if len(actives) > 0 {
		active = actives[0]
	}

	units := make([]Unit, 0, len(holders))
	for _, id := range slices.Sorted(maps.Keys(holders)) {
		hs := holders[id]
		candidates := make([]string, len(hs))
		for i, h := range hs {
			candidates[i] = h.member.ID
		}
		slices.Sort(candidates)
		units = append(units, Unit{
			ID:         id,
			Owner:      chooseOwner(active, hs),
			Candidates: candidates,
		})
	}
	return units
}

// chooseOwner applies the unit rules: the group's active member if it has the unit; else the member that collects
// it, the first-ranked if several claim it; else, while an active member is visible, the first-ranked holder. With
// no active member visible, nothing new is claimed.
func chooseOwner(active string, hs []holder) string {
	if active != "" && slices.ContainsFunc(hs, func(h holder) bool { return h.member.ID == active }) {
		return active
	}
	var claimant *Member
	for i := range hs {
		if hs[i].collecting && (claimant == nil || compareRank(hs[i].member, *claimant) < 0) {
			claimant = &hs[i].member
		}
	}
	switch {
	case claimant != nil:
		return claimant.ID
	case active != "":
		return slices.MinFunc(hs, func(a, b holder) int { return compareRank(a.member, b.member) }).member.ID
	default:
		return ""
	}
}

func (c *Core) nextEvaluation(now time.Time) time.Time {
	var next time.Time
	earlier := func(t time.Time) {
		if t.After(now) && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}
	if c.state == StatePending {
		earlier(c.noActiveSince.Add(c.cfg.HoldDown))
		earlier(c.noActiveSince.Add(2 * c.cfg.HoldDown))
	}
	for _, renewed := range c.leases {
		earlier(renewed.Add(c.cfg.LeaseTTL))
	}
	return next
}

// activeMembers returns the IDs of the active members, first-ranked first.
func activeMembers(members []Member) []string {
	var actives []Member
	for _, m := range members {
		if m.State == StateActive {
			actives = append(actives, m)
		}
	}
	slices.SortFunc(actives, compareRank)
	var ids []string
	for _, m := range actives {
		ids = append(ids, m.ID)
	}
	return ids
}

func firstRanked(members []Member, match func(Member) bool) (Member, bool) {
	var first Member
	found := false
	for _, m := range members {
		if match(m) && (!found || compareRank(m, first) < 0) {
			first, found = m, true
		}
	}
	return first, found
}

// compareRank orders members by rank: the higher takeover epoch first, then the lower ID.
func compareRank(a, b Member) int {
	if r := cmp.Compare(b.Epoch, a.Epoch); r != 0 {
		return r
	}
	return cmp.Compare(a.ID, b.ID)
}
