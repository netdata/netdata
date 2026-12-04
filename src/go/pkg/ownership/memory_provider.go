// SPDX-License-Identifier: GPL-3.0-or-later

package ownership

import (
	"cmp"
	"crypto/rand"
	"encoding/binary"
	"slices"
	"sync"
	"time"
)

// MemoryProvider is an in-memory Provider for tests. It keeps leases as the
// contract says and answers from verdicts the test sets; it does not
// coordinate with anything.
//
// Without SetGroups every group is accepted and an empty group is its own
// group. With SetGroups, an unknown group answers StatusNoGroup and an empty
// group means the only configured group. A lease is held per consumer, group
// as the consumer spells it, and unit, so a release through the empty group
// leaves the lease the same consumer holds through the explicit name.
type MemoryProvider struct {
	mu       sync.Mutex
	instance uint64
	lease    time.Duration
	renew    time.Duration
	now      func() time.Time
	groups   []string
	pending  bool
	fail     bool
	verdicts map[unitKey]Status
	leases   map[leaseKey]*Lease
	calls    int
}

// leaseKey names one lease holder: the unit carries the group as the
// consumer spells it.
type leaseKey struct {
	consumer uint64
	unit     unitKey
}

// Lease is one live lease of a MemoryProvider.
type Lease struct {
	ConsumerID   uint64
	ConsumerName string
	// Unit is the unit as the consumer sent it, its group as spelled.
	Unit Unit
	// Group is the group the provider resolved the spelling to.
	Group      string
	Collecting bool
	Expires    time.Time
}

// NewMemoryProvider returns a provider with a random instance, the default
// timing and the wall clock.
func NewMemoryProvider() *MemoryProvider {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return &MemoryProvider{
		instance: binary.LittleEndian.Uint64(b[:]) | 1,
		lease:    DefaultLease,
		renew:    DefaultRenew,
		now:      time.Now,
		verdicts: make(map[unitKey]Status),
		leases:   make(map[leaseKey]*Lease),
	}
}

// SetClock replaces the clock that lease expiry uses.
func (p *MemoryProvider) SetClock(now func() time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.now = now
}

// SetTiming sets the lease and renewal the provider applies and answers.
func (p *MemoryProvider) SetTiming(lease, renew time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lease, p.renew = lease, renew
}

// SetGroups configures the groups the provider knows; with none, every
// group is unknown. Until it is called, every group is accepted.
func (p *MemoryProvider) SetGroups(groups ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.groups = append([]string{}, groups...)
}

// SetPending makes every renewal answer StatusPending, as during a
// provider's start-up window. A pending renewal still renews a lease the
// consumer holds, and starts none for a unit without one.
func (p *MemoryProvider) SetPending(pending bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pending = pending
}

// SetFail makes every call fail.
func (p *MemoryProvider) SetFail(fail bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fail = fail
}

// SetVerdict sets the answer for a unit of a group (the resolved group when
// groups are configured). Units without a verdict are owned.
func (p *MemoryProvider) SetVerdict(group, id string, status Status) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.verdicts[unitKey{group: group, id: id}] = status
}

// Calls returns how many requests the provider has answered or failed.
func (p *MemoryProvider) Calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// Leases returns the live leases, ordered by consumer, spelled group and
// unit.
func (p *MemoryProvider) Leases() []Lease {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.expireLocked()
	out := make([]Lease, 0, len(p.leases))
	for _, l := range p.leases {
		out = append(out, *l)
	}
	slices.SortFunc(out, func(a, b Lease) int {
		return cmp.Or(cmp.Compare(a.ConsumerID, b.ConsumerID), cmp.Compare(a.Unit.Group, b.Unit.Group),
			cmp.Compare(a.Unit.ID, b.Unit.ID))
	})
	return out
}

// HandleOwnership implements Provider.
func (p *MemoryProvider) HandleOwnership(req *Request) (Reply, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.fail {
		return Reply{}, false
	}
	p.expireLocked()
	reply := Reply{ProviderInstance: p.instance, Lease: p.lease, Renew: p.renew, Statuses: make([]Status, len(req.Items))}
	for i, item := range req.Items {
		reply.Statuses[i] = p.applyLocked(req, item)
	}
	return reply, true
}

func (p *MemoryProvider) applyLocked(req *Request, item Item) Status {
	group, ok := p.resolveGroupLocked(item.Unit.Group)
	key := leaseKey{consumer: req.ConsumerID, unit: item.Unit.key()}
	if item.Release {
		delete(p.leases, key)
		return StatusReleased
	}
	lease := &Lease{
		ConsumerID:   req.ConsumerID,
		ConsumerName: req.ConsumerName,
		Unit:         item.Unit,
		Group:        group,
		Collecting:   item.Collecting,
		Expires:      p.now().Add(p.lease),
	}
	switch {
	case p.pending:
		// Still a heartbeat for a lease the consumer holds; no new lease is
		// started while undecided.
		if _, held := p.leases[key]; held && ok {
			p.leases[key] = lease
		}
		return StatusPending
	case !ValidUnitID(item.Unit.ID):
		return StatusInvalidUnit
	case !ok:
		return StatusNoGroup
	}
	p.leases[key] = lease
	if status, ok := p.verdicts[unitKey{group: group, id: item.Unit.ID}]; ok {
		return status
	}
	return StatusOwned
}

func (p *MemoryProvider) resolveGroupLocked(group string) (string, bool) {
	if p.groups == nil {
		return group, true
	}
	if group == "" {
		if len(p.groups) == 1 {
			return p.groups[0], true
		}
		return "", false
	}
	return group, slices.Contains(p.groups, group)
}

func (p *MemoryProvider) expireLocked() {
	now := p.now()
	for key, l := range p.leases {
		if !now.Before(l.Expires) {
			delete(p.leases, key)
		}
	}
}
