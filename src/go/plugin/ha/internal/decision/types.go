// SPDX-License-Identifier: GPL-3.0-or-later

// Package decision is the policy core of one high availability group: from what a member sees of its group, it
// decides the member's role, the group's active member and the owner of every ownership unit.
//
// The core is pure. It performs no I/O, starts no goroutines and never reads the clock: the caller passes the time
// and the membership view to every call. One Core serves one group and holds no state outside itself. See
// ARCHITECTURE.md for the states, rules and invariants.
package decision

import (
	"cmp"
	"slices"
	"time"
)

// Role is what a member advertises to its peers.
type Role uint8

const (
	// RoleStandby means the member is not the group's active member.
	RoleStandby Role = iota
	// RoleActive means the member is the group's active member as far as it knows.
	RoleActive
)

func (r Role) String() string {
	switch r {
	case RoleStandby:
		return "standby"
	case RoleActive:
		return "active"
	default:
		return "unknown"
	}
}

// State is the member's own state. Pending and standby are both advertised as RoleStandby.
type State uint8

const (
	// StatePending means no active member is visible and the member waits for the hold-down to take over.
	StatePending State = iota
	// StateStandby means another member is visible as active.
	StateStandby
	// StateActive means the member is active.
	StateActive
)

func (s State) String() string {
	switch s {
	case StatePending:
		return "pending"
	case StateStandby:
		return "standby"
	case StateActive:
		return "active"
	default:
		return "unknown"
	}
}

// Role returns the role a member in this state advertises.
func (s State) Role() Role {
	if s == StateActive {
		return RoleActive
	}
	return RoleStandby
}

// Member is what one member advertises to the others: its identity, role, takeover epoch and the units its local
// consumers hold leases on.
type Member struct {
	ID    string
	Role  Role
	Epoch uint64
	Units []string
}

// Config configures one group's core.
type Config struct {
	// Self is this member's identity. It MUST be unique within the group.
	Self string
	// HoldDown is how long a member waits without seeing an active member before it takes over.
	HoldDown time.Duration
	// LeaseTTL is how long a local consumer lease on a unit lasts without renewal.
	LeaseTTL time.Duration
}

// Unit is the decision about one ownership unit.
type Unit struct {
	// ID is the opaque unit identifier.
	ID string
	// Owner is the member that collects the unit, or empty when no owner is decided.
	Owner string
	// Candidates are the visible members that have the unit, sorted by ID.
	Candidates []string
}

// SingleCandidate reports whether only one visible member has the unit.
func (u Unit) SingleCandidate() bool {
	return len(u.Candidates) == 1
}

// Decision is the result of one evaluation.
type Decision struct {
	// State is this member's state.
	State State
	// Self is what this member advertises to its peers now. Units is sorted.
	Self Member
	// PersistEpoch is true when Self.Epoch changed since the previous decision. The caller MUST persist it before it
	// publishes Self.
	PersistEpoch bool
	// Active is the group's active member as this member sees it, or empty when none is visible.
	Active string
	// ActiveMembers lists every visible active member, this member included, first-ranked first. More than one
	// means a split.
	ActiveMembers []string
	// Units lists every unit this member or a visible peer has, sorted by ID.
	Units []Unit
	// NextEvaluation is when the decision can change without a new view or lease: the end of a hold-down or the
	// expiry of a lease. It is zero when nothing is scheduled.
	NextEvaluation time.Time
}

// Split reports whether more than one active member is visible.
func (d Decision) Split() bool {
	return len(d.ActiveMembers) > 1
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
