// SPDX-License-Identifier: GPL-3.0-or-later

// Package status holds the in-memory state every running group publishes for the plugin's Functions: the member and
// unit rows the status Function shows, and the control hook the operator Functions call. ha.New creates one Registry
// and passes it to every group job and to the Functions; nothing in it is package-global.
package status

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
)

// Role is a member's role in its group.
type Role string

const (
	RoleStandby Role = "standby"
	RolePending Role = "pending"
	RoleActive  Role = "active"
	// RoleForcedStandby is a member an operator holds out of the group's decisions.
	RoleForcedStandby Role = "forced_standby"
)

// Roles lists every role a member can report, in a fixed order.
var Roles = []Role{RoleActive, RolePending, RoleStandby, RoleForcedStandby}

// Action is an operator request to the local member of a running group.
type Action int

const (
	// ActionTakeover makes the member active. It ends a forced standby.
	ActionTakeover Action = iota + 1
	// ActionHold holds the member in forced standby.
	ActionHold
	// ActionResume ends a forced standby.
	ActionResume
)

// ControlResult is the local member's role and takeover epoch once a control request is applied, and what the request
// did.
type ControlResult struct {
	Role   Role
	Epoch  uint64
	Result string
	// Changed reports whether the request changed this member; it is false for a request that found the member as it
	// asks (already active, already held, not held).
	Changed bool
}

// Control applies an operator request in the group's runtime and returns once the runtime has saved and decided
// what follows from it. It returns ErrStopped when the group stops first, and the context's error when ctx ends first,
// in which case the request may still apply.
type Control func(ctx context.Context, action Action) (ControlResult, error)

var (
	// ErrNotRunning means the group does not run on this Agent, or runs without a control hook.
	ErrNotRunning = errors.New("group is not running on this Agent")
	// ErrStopped means the group stopped before it applied the request.
	ErrStopped = errors.New("the group stopped before the request was applied")
)

// Membership is whether a member is part of its group as the local member sees it.
type Membership string

const (
	// MembershipAlive means the member answers. A member that falls silent stays alive until it is declared failed.
	MembershipAlive Membership = "alive"
	// MembershipFailed means the member stopped answering, or a configured peer matches no known member.
	MembershipFailed Membership = "failed"
	// MembershipLeft means the member left the group.
	MembershipLeft Membership = "left"
)

// Memberships lists every membership value, in a fixed order.
var Memberships = []Membership{MembershipAlive, MembershipFailed, MembershipLeft}

// Identity identifies one coordinator: the Agent's machine GUID and its host name.
type Identity struct {
	ID   string
	Name string
}

// MemberRow is what a group knows about one of its members.
type MemberRow struct {
	// Identity is empty for a configured peer that matches no known member; Address then holds its configured entry.
	Identity
	// Address is the member's peer address, or the configured entry of a peer that matches no known member.
	Address string
	// Local is true for the local member.
	Local      bool
	Membership Membership
	// Role and Epoch are what the member last advertised; Role is empty unless the member is alive.
	Role  Role
	Epoch uint64
	// Since is when the member entered Role or, when it is not alive, its membership.
	Since time.Time
	// Status is the local member's network status; empty for peers.
	Status string
}

// UnitRow is what a group knows about one ownership unit: the member that collects it and the members that have it.
type UnitRow struct {
	ID string
	// Module and Job label one of the local jobs that hold the unit, as its plugin's consumer reports it: of that
	// plugin's jobs, the job with the smallest key. When several plugins hold the unit, they are those of the latest
	// renewal. They are empty for a unit only peers have.
	Module string
	Job    string
	// Owner is the member that collects the unit; empty when no owner is decided.
	Owner Identity
	// Candidates are the visible members whose consumers hold the unit, sorted by ID. One candidate means no other
	// member can take the unit over.
	Candidates []Identity
}

// Group is a snapshot of one running group: its members and the units any of them has.
type Group struct {
	Name    string
	Members []MemberRow
	Units   []UnitRow
}

// Registry is the set of running groups. It is safe for concurrent use.
type Registry struct {
	mu     sync.Mutex
	groups map[string]published
	next   uint64
}

// published is a group's entry: the token of the publication that owns it, its rows and its control hook.
type published struct {
	token   uint64
	members []MemberRow
	units   []UnitRow
	control Control
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{
		groups: make(map[string]published),
	}
}

// Publication is one group's entry in the registry. Update replaces its rows; Close removes it.
type Publication struct {
	registry *Registry
	group    string
	token    uint64
	once     sync.Once
}

// Publish adds or replaces the group's entry. control, when set, serves the operator requests; Registry.Control calls
// it without holding the registry's lock. A replaced publication's Update and Close leave its successor in place.
func (r *Registry) Publish(group Group, control Control) *Publication {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next++
	r.groups[group.Name] = published{
		token:   r.next,
		members: slices.Clone(group.Members),
		units:   slices.Clone(group.Units),
		control: control,
	}
	return &Publication{
		registry: r,
		group:    group.Name,
		token:    r.next,
	}
}

// Update replaces the group's member and unit rows, unless a successor replaced the publication.
func (p *Publication) Update(members []MemberRow, units []UnitRow) {
	r := p.registry
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry, ok := r.groups[p.group]; ok && entry.token == p.token {
		entry.members = slices.Clone(members)
		entry.units = slices.Clone(units)
		r.groups[p.group] = entry
	}
}

// Close removes the group's entry, unless a successor replaced the publication. Only the first call has an effect.
func (p *Publication) Close() {
	p.once.Do(func() {
		r := p.registry
		r.mu.Lock()
		defer r.mu.Unlock()
		if entry, ok := r.groups[p.group]; ok && entry.token == p.token {
			delete(r.groups, p.group)
		}
	})
}

// Groups returns every published group, sorted by name. A unit's candidate list is shared with the registry and
// MUST NOT be modified.
func (r *Registry) Groups() []Group {
	r.mu.Lock()
	defer r.mu.Unlock()
	groups := make([]Group, 0, len(r.groups))
	for name, entry := range r.groups {
		groups = append(groups, Group{
			Name:    name,
			Members: slices.Clone(entry.members),
			Units:   slices.Clone(entry.units),
		})
	}
	slices.SortFunc(groups, func(a, b Group) int { return strings.Compare(a.Name, b.Name) })
	return groups
}

// Control applies an operator request to the local member of the running group; see Control. It returns ErrNotRunning
// when no such group runs. The hook is called after the lock is released: the group's runtime takes the lock to
// update its rows while it applies the request.
func (r *Registry) Control(ctx context.Context, group string, action Action) (ControlResult, error) {
	r.mu.Lock()
	entry, ok := r.groups[group]
	r.mu.Unlock()
	if !ok || entry.control == nil {
		return ControlResult{}, ErrNotRunning
	}
	return entry.control(ctx, action)
}
