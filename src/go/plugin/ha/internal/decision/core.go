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
	// held is set by Hold and cleared by Release or a takeover: the member is in forced standby.
	held bool

	// units holds the units this member has: those its local consumers hold a lease on, as the caller last set them.
	units map[string]bool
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
	return &Core{
		cfg:           cfg,
		state:         StatePending,
		epoch:         epoch,
		maxSeen:       epoch,
		noActiveSince: now,
		units:         make(map[string]bool),
		collecting:    make(map[string]bool),
	}, nil
}

// SetUnits replaces the units this member has: the units its local consumers hold a live lease on. The caller owns
// the leases; the next evaluation decides with this set. Empty units are ignored.
func (c *Core) SetUnits(units []string) {
	clear(c.units)
	for _, u := range units {
		if u != "" {
			c.units[u] = true
		}
	}
}

// Promote requests that this member become active, for an operator handover. The next evaluation applies it with an
// epoch above every epoch the member has seen, so the previous active member steps down when it sees this one. It
// also ends a forced standby, and a later Hold cancels it. It has no effect on an active member that is not held.
func (c *Core) Promote() {
	c.promote = true
	c.held = false
}

// Hold puts this member in forced standby from the next evaluation until Release or a takeover: it gives up the active
// role and every unit, takes no part in the election and is never a unit's candidate. Its epoch does not change. It
// cancels a promotion not yet applied.
func (c *Core) Hold() {
	c.held = true
	c.promote = false
}

// Release ends a forced standby. From the next evaluation the member follows the ordinary rules: standby when it sees
// an active member, otherwise pending with the hold-down counted from that evaluation. It claims nothing, so no unit
// another member owns moves back to it; a unit no other candidate has is its own again by the ordinary unit rules. It
// has no effect on a member that is not held.
func (c *Core) Release() {
	c.held = false
}

// Held reports whether the member is in forced standby or will be from the next evaluation.
func (c *Core) Held() bool {
	return c.held
}

// Evaluate decides with the peers this member sees now. Peers carry what each one last advertised; entries with an
// empty ID or this member's ID are ignored, and of two entries with one ID the first-ranked is used, the more
// advanced state (active, then standby, then forced standby, then pending) breaking a tie.
func (c *Core) Evaluate(now time.Time, peers []Member) Decision {
	view := c.normalize(peers)
	for i, p := range view {
		c.maxSeen = max(c.maxSeen, p.Epoch)
		if p.State == StateForcedStandby {
			// A held member advertises no units: a held peer's list arrived after its new state and is stale.
			view[i].Units = nil
		}
	}

	c.updateState(now, view)

	// This member takes part in the decision with the claims of its previous decision, as its peers do. In forced
	// standby its units are listed but it is never their candidate, and it advertises none of them.
	self := Member{
		ID:    c.cfg.Self,
		State: c.state,
		Epoch: c.epoch,
	}
	for _, id := range slices.Sorted(maps.Keys(c.units)) {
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
	if c.state == StateForcedStandby {
		d.Self.Units = nil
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
		return cmp.Compare(advancement(b.State), advancement(a.State))
	})
	return slices.CompactFunc(view, func(a, b Member) bool { return a.ID == b.ID })
}

// advancement orders states for the tie-break of two entries with one ID and equal rank: a member that sees an active
// member is more advanced than one held out of the group, which is more advanced than one that waits to take over.
func advancement(s State) int {
	switch s {
	case StateActive:
		return 3
	case StateStandby:
		return 2
	case StateForcedStandby:
		return 1
	default:
		return 0
	}
}

func (c *Core) updateState(now time.Time, view []Member) {
	selfRank := Member{
		ID:    c.cfg.Self,
		Epoch: c.epoch,
	}
	activePeer, hasActivePeer := firstRanked(view, func(m Member) bool { return m.State == StateActive })

	// A released member leaves forced standby by the branches below: standby when it sees an active member, otherwise
	// pending from now.
	switch {
	case c.promote && c.state != StateActive:
		c.takeOver()
	case c.held:
		c.state = StateForcedStandby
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

// decideUnits builds the candidates and owner of every unit known to this member or a visible peer. A member in
// forced standby, which only this member can be with units listed, lists its units but is never their candidate.
func decideUnits(members []Member, actives []string) []Unit {
	holders := make(map[string][]holder)
	for _, m := range members {
		for _, u := range m.Units {
			if u.ID == "" {
				continue
			}
			hs, listed := holders[u.ID]
			if !listed {
				holders[u.ID] = nil
			}
			if m.State == StateForcedStandby {
				continue
			}
			// Members are visited one at a time, so a unit repeated in one list shows up as a repeated last holder.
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
		var owner string
		if len(hs) > 0 {
			owner = chooseOwner(active, hs)
		}
		units = append(units, Unit{
			ID:         id,
			Owner:      owner,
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
