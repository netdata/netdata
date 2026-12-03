// SPDX-License-Identifier: GPL-3.0-or-later

// Package status holds the in-memory state every running group publishes for the
// plugin's status Function. The binary owns one Registry and passes it to every
// group job and to the Function; nothing in it is package-global.
package status

import (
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
)

// Roles lists every role a member can report, in a fixed order.
var Roles = []Role{RoleActive, RolePending, RoleStandby}

// Member identifies one coordinator: the Agent's machine GUID and its host name.
type Member struct {
	ID   string
	Name string
}

// MemberState is what a group knows about one of its members.
type MemberState struct {
	Member
	Role  Role
	Epoch uint64
	// Since is when the member entered Role.
	Since time.Time
}

// Group is a snapshot of one running group and its members.
type Group struct {
	Name    string
	Members []MemberState
}

// Registry is the set of running groups. It is safe for concurrent use.
type Registry struct {
	mu     sync.Mutex
	groups map[string]published
	next   uint64
}

type published struct {
	token   uint64
	members []MemberState
}

func NewRegistry() *Registry {
	return &Registry{
		groups: make(map[string]published),
	}
}

// Publication is one group's entry in the registry. Close removes it.
type Publication struct {
	registry *Registry
	group    string
	token    uint64
	once     sync.Once
}

// Publish adds or replaces the group's entry. A replaced publication's Close
// leaves its successor in place.
func (r *Registry) Publish(group string, members []MemberState) *Publication {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next++
	r.groups[group] = published{
		token:   r.next,
		members: slices.Clone(members),
	}
	return &Publication{
		registry: r,
		group:    group,
		token:    r.next,
	}
}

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

// Groups returns every published group, sorted by name.
func (r *Registry) Groups() []Group {
	r.mu.Lock()
	defer r.mu.Unlock()
	groups := make([]Group, 0, len(r.groups))
	for name, entry := range r.groups {
		groups = append(groups, Group{
			Name:    name,
			Members: slices.Clone(entry.members),
		})
	}
	slices.SortFunc(groups, func(a, b Group) int { return strings.Compare(a.Name, b.Name) })
	return groups
}
