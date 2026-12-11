// SPDX-License-Identifier: GPL-3.0-or-later

package ownership

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Unix(1_700_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func renewItem(group, id string) Item {
	return Item{Collecting: true, Unit: Unit{ID: id, Group: group, Module: "snmp", Job: "job-" + id}}
}

func TestMemoryProviderAnswers(t *testing.T) {
	tests := map[string]struct {
		setup func(*MemoryProvider)
		item  Item
		want  Status
	}{
		"owned by default":      {item: renewItem("", "manual:a"), want: StatusOwned},
		"verdict":               {setup: func(p *MemoryProvider) { p.SetVerdict("dc1", "manual:a", StatusStandby) }, item: renewItem("dc1", "manual:a"), want: StatusStandby},
		"pending":               {setup: func(p *MemoryProvider) { p.SetPending(true) }, item: renewItem("", "manual:a"), want: StatusPending},
		"invalid unit":          {item: renewItem("", "bad"), want: StatusInvalidUnit},
		"unknown group":         {setup: func(p *MemoryProvider) { p.SetGroups("dc1") }, item: renewItem("dc2", "manual:a"), want: StatusNoGroup},
		"empty group, one":      {setup: func(p *MemoryProvider) { p.SetGroups("dc1") }, item: renewItem("", "manual:a"), want: StatusOwned},
		"empty group, two":      {setup: func(p *MemoryProvider) { p.SetGroups("dc1", "dc2") }, item: renewItem("", "manual:a"), want: StatusNoGroup},
		"no groups":             {setup: func(p *MemoryProvider) { p.SetGroups() }, item: renewItem("dc1", "manual:a"), want: StatusNoGroup},
		"release without lease": {item: Item{Release: true, Unit: Unit{ID: "manual:a"}}, want: StatusReleased},
		"empty group resolves to the verdict's group": {
			setup: func(p *MemoryProvider) {
				p.SetGroups("dc1")
				p.SetVerdict("dc1", "manual:a", StatusStandby)
			},
			item: renewItem("", "manual:a"),
			want: StatusStandby,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			p := NewMemoryProvider()
			if tc.setup != nil {
				tc.setup(p)
			}
			reply, ok := p.HandleOwnership(&Request{ConsumerID: 1, ConsumerName: "go.d", Items: []Item{tc.item}})
			require.True(t, ok)
			assert.Equal(t, []Status{tc.want}, reply.Statuses)
			assert.Empty(t, replyContractViolation(&Request{Items: []Item{tc.item}}, &reply))
		})
	}
}

func TestMemoryProviderLeases(t *testing.T) {
	clock := newFakeClock()
	p := NewMemoryProvider()
	p.SetClock(clock.Now)
	p.SetGroups("dc1")

	_, ok := p.HandleOwnership(&Request{ConsumerID: 1, ConsumerName: "go.d", Items: []Item{renewItem("", "manual:a"), renewItem("dc1", "manual:a"), renewItem("dc1", "manual:b")}})
	require.True(t, ok)
	_, ok = p.HandleOwnership(&Request{ConsumerID: 2, ConsumerName: "ibm.d", Items: []Item{renewItem("dc1", "manual:a")}})
	require.True(t, ok)

	expires := clock.Now().Add(DefaultLease)
	lease := func(consumer uint64, name, spelling, id string) Lease {
		return Lease{
			ConsumerID:   consumer,
			ConsumerName: name,
			Unit:         Unit{ID: id, Group: spelling, Module: "snmp", Job: "job-" + id},
			Group:        "dc1",
			Collecting:   true,
			Expires:      expires,
		}
	}
	assert.Equal(t, []Lease{
		lease(1, "go.d", "", "manual:a"),
		lease(1, "go.d", "dc1", "manual:a"),
		lease(1, "go.d", "dc1", "manual:b"),
		lease(2, "ibm.d", "dc1", "manual:a"),
	}, p.Leases())

	// A release ends only the lease the consumer holds through that spelling:
	// the same consumer's lease through the explicit name stays, and so does
	// the other consumer's.
	_, ok = p.HandleOwnership(&Request{ConsumerID: 1, Items: []Item{{Release: true, Unit: Unit{ID: "manual:a"}}}})
	require.True(t, ok)
	assert.Equal(t, []Lease{
		lease(1, "go.d", "dc1", "manual:a"),
		lease(1, "go.d", "dc1", "manual:b"),
		lease(2, "ibm.d", "dc1", "manual:a"),
	}, p.Leases())

	clock.Advance(DefaultLease)
	assert.Empty(t, p.Leases())
	assert.Equal(t, 3, p.Calls())
}

func TestMemoryProviderPendingRenewsLease(t *testing.T) {
	clock := newFakeClock()
	p := NewMemoryProvider()
	p.SetClock(clock.Now)
	_, ok := p.HandleOwnership(&Request{ConsumerID: 1, ConsumerName: "go.d", Items: []Item{renewItem("dc1", "manual:a")}})
	require.True(t, ok)

	// A renewal answered PENDING is still a heartbeat: it renews the lease
	// the consumer holds, and starts none for a unit without one.
	clock.Advance(DefaultLease / 2)
	p.SetPending(true)
	reply, ok := p.HandleOwnership(&Request{ConsumerID: 1, ConsumerName: "go.d", Items: []Item{renewItem("dc1", "manual:a"), renewItem("dc1", "manual:b")}})
	require.True(t, ok)
	assert.Equal(t, []Status{StatusPending, StatusPending}, reply.Statuses)

	clock.Advance(DefaultLease / 2)
	want := Lease{
		ConsumerID:   1,
		ConsumerName: "go.d",
		Unit:         Unit{ID: "manual:a", Group: "dc1", Module: "snmp", Job: "job-manual:a"},
		Group:        "dc1",
		Collecting:   true,
		Expires:      clock.Now().Add(DefaultLease / 2),
	}
	assert.Equal(t, []Lease{want}, p.Leases())
}

func TestMemoryProviderFail(t *testing.T) {
	p := NewMemoryProvider()
	p.SetFail(true)
	_, ok := p.HandleOwnership(&Request{ConsumerID: 1, Items: []Item{renewItem("", "manual:a")}})
	assert.False(t, ok)
	assert.Empty(t, p.Leases())
}
