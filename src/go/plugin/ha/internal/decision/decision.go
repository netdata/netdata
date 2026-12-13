// SPDX-License-Identifier: GPL-3.0-or-later

// Package decision is the policy core of one high availability group: from what a member sees of its group, it
// decides the member's role, the group's active member and the owner of every ownership unit.
//
// The core is pure. It performs no I/O, starts no goroutines and never reads the clock: the caller passes the time
// and the membership view to every call. One Core serves one group and holds no state outside itself. See
// ARCHITECTURE.md for the roles, rules and invariants.
package decision

import (
	"cmp"
	"slices"
	"time"
)

// Role is a member's role in its group. Members advertise it to each other.
type Role uint8

const (
	// RolePending means no active member is visible and the member waits for the hold-down to take over.
	RolePending Role = iota
	// RoleStandby means another member is visible as active.
	RoleStandby
	// RoleActive means the member is active.
	RoleActive
	// RoleForcedStandby means an operator holds the member out of the group's decisions until it is resumed or
	// promoted: it is never active, never a unit's candidate or owner, and never waited for.
	RoleForcedStandby
)

func (r Role) String() string {
	switch r {
	case RolePending:
		return "pending"
	case RoleStandby:
		return "standby"
	case RoleActive:
		return "active"
	case RoleForcedStandby:
		return "forced_standby"
	default:
		return "unknown"
	}
}

// Member is what one member advertises to the others: its identity, role, takeover epoch and the units its local
// consumers hold leases on.
type Member struct {
	ID    string
	Role  Role
	Epoch uint64
	Units []AdvertisedUnit
	// UnitsMissing is set by the caller for a peer whose unit list it has not received yet; Units is then empty. A
	// member never advertises it.
	UnitsMissing bool
}

// AdvertisedUnit is one unit in a member's advertisement.
type AdvertisedUnit struct {
	// ID is the opaque unit identifier.
	ID string
	// Collecting is true when the member owns the unit by its own latest decision.
	Collecting bool
}

// Config configures one group's core.
type Config struct {
	// Self is this member's identity. It MUST be unique within the group.
	Self string
	// HoldDown is how long a member waits without seeing an active member before it takes over.
	HoldDown time.Duration
	// UnitListWait is how long no new claim of a unit the active member does not have is made while a visible peer's
	// unit list is missing, from the first evaluation that sees the peer without one. Zero means no wait.
	UnitListWait time.Duration
}

// Unit is the decision about one ownership unit.
type Unit struct {
	// ID is the opaque unit identifier.
	ID string
	// Owner is the member that collects the unit, or empty when no owner is decided.
	Owner string
	// Candidates are the visible members that have the unit and are not in forced standby, sorted by ID. It is empty
	// for a unit that only members in forced standby have.
	Candidates []string
}

// SingleCandidate reports whether only one visible member can collect the unit.
func (u Unit) SingleCandidate() bool {
	return len(u.Candidates) == 1
}

// Decision is the result of one evaluation.
type Decision struct {
	// Self is what this member advertises to its peers now, its role and the units it owns included. Units is
	// sorted by ID; it is empty in forced standby, so peers never count the member as a candidate.
	Self Member
	// PersistEpoch is true when Self.Epoch changed since the previous decision. The caller MUST persist it before it
	// publishes Self.
	PersistEpoch bool
	// ActiveMembers lists every visible active member, this member included, first-ranked first. More than one
	// means a split.
	ActiveMembers []string
	// Units lists every unit this member or a visible peer advertises, sorted by ID. In forced standby it also lists
	// this member's own units.
	Units []Unit
	// NextEvaluation is when the decision can change without a new view or unit set: the end of a hold-down or of a
	// wait for a peer's unit list. It is zero when nothing is scheduled.
	NextEvaluation time.Time
}

// Unit returns the decision about one unit.
func (d Decision) Unit(id string) (Unit, bool) {
	i, ok := slices.BinarySearchFunc(d.Units, id, func(u Unit, id string) int { return cmp.Compare(u.ID, id) })
	if !ok {
		return Unit{}, false
	}
	return d.Units[i], true
}

// Owns reports whether this member owns the unit.
func (d Decision) Owns(unit string) bool {
	u, ok := d.Unit(unit)
	return ok && u.Owner != "" && u.Owner == d.Self.ID
}
