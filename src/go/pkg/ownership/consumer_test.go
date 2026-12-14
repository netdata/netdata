// SPDX-License-Identifier: GPL-3.0-or-later

package ownership

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testToken = 0x5eed

// testEndpoint is a run directory with an optional running server.
type testEndpoint struct {
	t        *testing.T
	runDir   string
	provider *MemoryProvider
	server   *Server
	done     chan error
}

func newTestEndpoint(t *testing.T, provider *MemoryProvider) *testEndpoint {
	t.Helper()
	e := &testEndpoint{t: t, runDir: shortTempDir(t), provider: provider}
	t.Cleanup(e.stop)
	return e
}

func (e *testEndpoint) start() {
	e.t.Helper()
	e.startWith(e.provider)
}

func (e *testEndpoint) startWith(provider Provider) {
	e.t.Helper()
	e.server = NewServer(e.runDir, testToken, provider, mutedLogger())
	e.done = make(chan error, 1)
	server := e.server
	go func() { e.done <- server.Run() }()
	select {
	case <-server.Listening():
	case err := <-e.done:
		e.t.Fatalf("server stopped before listening: %v", err)
	case <-time.After(10 * time.Second):
		e.t.Fatal("server not listening after 10s")
	}
}

func (e *testEndpoint) stop() {
	if e.server == nil {
		return
	}
	e.server.Stop()
	if err := <-e.done; err != nil {
		e.t.Errorf("server run: %v", err)
	}
	e.server = nil
}

// changeLog records each OnChange with the decision read at that moment;
// the tests run cycles on their own goroutine, so nothing races with it.
type changeLog struct {
	mu  sync.Mutex
	c   *Consumer
	got []string
}

func (l *changeLog) record(key string) {
	d, _ := l.c.Decision(key)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.got = append(l.got, fmt.Sprintf("%s collect=%v %s", key, d.Collect, d.Answer))
}

func (l *changeLog) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	got := l.got
	l.got = nil
	return got
}

func newTestConsumer(t *testing.T, e *testEndpoint, clock *fakeClock) (*Consumer, *changeLog) {
	t.Helper()
	changes := &changeLog{}
	c, err := NewConsumer(ConsumerConfig{RunDir: e.runDir, AuthToken: testToken, Name: "go.d", OnChange: changes.record, Log: mutedLogger(), now: clock.Now})
	require.NoError(t, err)
	changes.c = c
	t.Cleanup(c.closeClient)
	return c, changes
}

func testUnit(id string) Unit {
	return Unit{ID: id, Group: "dc1", Module: "snmp", Job: "job-" + strings.TrimPrefix(id, "manual:")}
}

func decision(t *testing.T, c *Consumer, key string) Decision {
	t.Helper()
	d, ok := c.Decision(key)
	require.True(t, ok, "no decision for %q", key)
	return d
}

func TestConsumerFollowsAnswers(t *testing.T) {
	tests := map[string]struct {
		first, second Status
		want          []Decision
	}{
		"owned":                       {first: StatusOwned, second: StatusOwned, want: []Decision{{true, StatusOwned}, {true, StatusOwned}}},
		"standby then owned":          {first: StatusStandby, second: StatusOwned, want: []Decision{{false, StatusStandby}, {true, StatusOwned}}},
		"owned then standby":          {first: StatusOwned, second: StatusStandby, want: []Decision{{true, StatusOwned}, {false, StatusStandby}}},
		"pending keeps standby":       {first: StatusStandby, second: StatusPending, want: []Decision{{false, StatusStandby}, {false, StatusPending}}},
		"pending keeps owned":         {first: StatusOwned, second: StatusPending, want: []Decision{{true, StatusOwned}, {true, StatusPending}}},
		"pending first stays standby": {first: StatusPending, second: StatusPending, want: []Decision{{false, StatusPending}, {false, StatusPending}}},
		"no group collects":           {first: StatusStandby, second: StatusNoGroup, want: []Decision{{false, StatusStandby}, {true, StatusNoGroup}}},
		"invalid unit collects":       {first: StatusInvalidUnit, second: StatusInvalidUnit, want: []Decision{{true, StatusInvalidUnit}, {true, StatusInvalidUnit}}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			e := newTestEndpoint(t, NewMemoryProvider())
			e.start()
			clock := newFakeClock()
			c, _ := newTestConsumer(t, e, clock)

			assert.Equal(t, Decision{Collect: false, Answer: StatusNone}, c.Set("j1", testUnit("manual:a")))
			var got []Decision
			for _, status := range []Status{tc.first, tc.second} {
				e.provider.SetVerdict("dc1", "manual:a", status)
				c.cycle(context.Background())
				got = append(got, decision(t, c, "j1"))
				clock.Advance(NoAnswerGrace)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestConsumerReportsJobsAndCollecting(t *testing.T) {
	e := newTestEndpoint(t, NewMemoryProvider())
	e.start()
	clock := newFakeClock()
	e.provider.SetClock(clock.Now)
	c, changes := newTestConsumer(t, e, clock)

	c.Set("j1", testUnit("manual:a"))
	c.Set("j2", testUnit("manual:a"))
	c.Set("j3", testUnit("manual:b"))
	c.SetCollecting("j2", true)
	c.cycle(context.Background())

	assert.Equal(t, []string{"j1 collect=true owned", "j2 collect=true owned", "j3 collect=true owned"}, slices.Sorted(slices.Values(changes.take())))
	expires := clock.Now().Add(DefaultLease)
	assert.Equal(t, []Lease{
		{ConsumerID: c.ID(), ConsumerName: "go.d", Unit: testUnit("manual:a"), Group: "dc1", Collecting: true, Expires: expires},
		{ConsumerID: c.ID(), ConsumerName: "go.d", Unit: testUnit("manual:b"), Group: "dc1", Expires: expires},
	}, e.provider.Leases())
	assert.Equal(t, 1, e.provider.Calls(), "one request for three jobs")

	// A later Set of the same unit (the node became known) keeps the
	// decision and updates the label.
	u := testUnit("manual:b")
	u.NodeID = [16]byte{1}
	assert.Equal(t, Decision{Collect: true, Answer: StatusOwned}, c.Set("j3", u))
	c.cycle(context.Background())
	assert.Empty(t, changes.take())
	assert.Equal(t, u, e.provider.Leases()[1].Unit)
}

func TestConsumerRelease(t *testing.T) {
	e := newTestEndpoint(t, NewMemoryProvider())
	e.start()
	clock := newFakeClock()
	c, _ := newTestConsumer(t, e, clock)

	c.Set("j1", testUnit("manual:a"))
	c.Set("j2", testUnit("manual:a"))
	c.Set("j3", testUnit("manual:b"))
	c.cycle(context.Background())
	require.Len(t, e.provider.Leases(), 2)

	// The unit stays while another job holds it.
	c.Remove("j1")
	c.cycle(context.Background())
	assert.Len(t, e.provider.Leases(), 2)

	c.Remove("j2")
	c.cycle(context.Background())
	leases := e.provider.Leases()
	require.Len(t, leases, 1)
	assert.Equal(t, "manual:b", leases[0].Unit.ID)
	_, ok := c.Decision("j2")
	assert.False(t, ok)

	// Moving a job to another unit releases the old one.
	c.Set("j3", testUnit("manual:c"))
	c.cycle(context.Background())
	leases = e.provider.Leases()
	require.Len(t, leases, 1)
	assert.Equal(t, "manual:c", leases[0].Unit.ID)
}

// TestConsumerReleaseKeepsSharedProviderLease removes a job that names the
// provider's only group as empty while another job names it explicitly. The
// consumer sends the two spellings as two units, and the provider keeps one
// holder per spelling, so the release must leave the explicit one's lease.
func TestConsumerReleaseKeepsSharedProviderLease(t *testing.T) {
	e := newTestEndpoint(t, NewMemoryProvider())
	e.provider.SetGroups("dc1")
	e.start()
	c, _ := newTestConsumer(t, e, newFakeClock())

	implicit := testUnit("manual:a")
	implicit.Group = ""
	c.Set("implicit", implicit)
	c.Set("explicit", testUnit("manual:a"))
	c.cycle(context.Background())
	require.Len(t, e.provider.Leases(), 2)

	c.Remove("implicit")
	c.cycle(context.Background())
	leases := e.provider.Leases()
	require.Len(t, leases, 1)
	assert.Equal(t, testUnit("manual:a"), leases[0].Unit)
	assert.Equal(t, Decision{Collect: true, Answer: StatusOwned}, decision(t, c, "explicit"))
}

func TestConsumerReleaseWhileUnreachable(t *testing.T) {
	e := newTestEndpoint(t, NewMemoryProvider())
	e.start()
	clock := newFakeClock()
	c, _ := newTestConsumer(t, e, clock)
	c.Set("j1", testUnit("manual:a"))
	c.cycle(context.Background())
	e.stop()

	c.Remove("j1")
	c.cycle(context.Background())
	c.mu.Lock()
	pending := len(c.releases)
	c.mu.Unlock()
	assert.Equal(t, 1, pending, "release kept for retry")

	// Once the lease it ends has run out, the release is dropped.
	clock.Advance(DefaultLease)
	c.cycle(context.Background())
	c.mu.Lock()
	pending = len(c.releases)
	c.mu.Unlock()
	assert.Zero(t, pending)
	assert.Nil(t, c.client, "no unit left: session closed")
}

func TestConsumerWithoutProvider(t *testing.T) {
	e := newTestEndpoint(t, NewMemoryProvider()) // never started
	clock := newFakeClock()
	c, changes := newTestConsumer(t, e, clock)

	c.Set("j1", testUnit("manual:a"))
	c.cycle(context.Background())
	assert.Equal(t, Decision{Collect: false, Answer: StatusNone}, decision(t, c, "j1"))

	clock.Advance(NoAnswerGrace - time.Second)
	c.cycle(context.Background())
	assert.Equal(t, Decision{Collect: false, Answer: StatusNone}, decision(t, c, "j1"))
	assert.Empty(t, changes.take())

	clock.Advance(time.Second)
	c.cycle(context.Background())
	assert.Equal(t, Decision{Collect: true, Answer: StatusNone}, decision(t, c, "j1"))
	assert.Equal(t, []string{"j1 collect=true none"}, changes.take())

	// The provider comes up: its answer wins over the fallback.
	e.provider.SetVerdict("dc1", "manual:a", StatusStandby)
	e.start()
	c.cycle(context.Background())
	assert.Equal(t, Decision{Collect: false, Answer: StatusStandby}, decision(t, c, "j1"))
}

func TestConsumerPendingThenSilence(t *testing.T) {
	e := newTestEndpoint(t, NewMemoryProvider())
	e.start()
	clock := newFakeClock()
	c, changes := newTestConsumer(t, e, clock)
	ctx := context.Background()
	for id, status := range map[string]Status{"new": StatusPending, "active": StatusOwned, "idle": StatusStandby} {
		e.provider.SetVerdict("dc1", "manual:"+id, status)
		c.Set(id, testUnit("manual:"+id))
	}
	c.cycle(ctx)
	e.provider.SetPending(true)
	// A live election can last much longer than the grace.
	for range 3 {
		clock.Advance(NoAnswerGrace)
		c.cycle(ctx)
		require.Equal(t, Decision{Answer: StatusPending}, decision(t, c, "new"))
	}
	changes.take()
	e.stop()
	clock.Advance(NoAnswerGrace - time.Second)
	c.cycle(ctx)
	assert.Equal(t, time.Second, c.nextWait(clock.Now()))
	assert.Empty(t, changes.take())
	clock.Advance(time.Second)
	c.cycle(ctx)
	assert.Equal(t, Decision{Collect: true, Answer: StatusPending}, decision(t, c, "new"))
	assert.Equal(t, Decision{Collect: true, Answer: StatusPending}, decision(t, c, "active"))
	assert.Equal(t, Decision{Answer: StatusPending}, decision(t, c, "idle"))
	assert.Equal(t, []string{"new collect=true pending"}, changes.take())
	clock.Advance(NoAnswerGrace)
	c.cycle(ctx)
	assert.Empty(t, changes.take())

	e.provider.SetPending(false)
	e.provider.SetVerdict("dc1", "manual:new", StatusStandby)
	e.start()
	c.cycle(ctx)
	assert.Equal(t, Decision{Answer: StatusStandby}, decision(t, c, "new"))
}

func TestConsumerReplyAfterSilenceDeadline(t *testing.T) {
	e := newTestEndpoint(t, NewMemoryProvider())
	clock := newFakeClock()
	e.provider.SetPending(true)
	e.startWith(providerFunc(func(req *Request) (Reply, bool) {
		if e.provider.Calls() == 1 {
			// The retry starts before the deadline but returns after it.
			clock.Advance(2 * time.Second)
		}
		return e.provider.HandleOwnership(req)
	}))
	c, changes := newTestConsumer(t, e, clock)
	ctx := context.Background()
	c.Set("job", testUnit("manual:a"))
	c.cycle(ctx)
	require.Equal(t, Decision{Answer: StatusPending}, decision(t, c, "job"))
	changes.take()
	clock.Advance(NoAnswerGrace - time.Second)
	c.cycle(ctx)
	require.Equal(t, Decision{Collect: true, Answer: StatusPending}, decision(t, c, "job"))
	assert.Equal(t, []string{"job collect=true pending"}, changes.take())
	clock.Advance(DefaultRenew)
	c.cycle(ctx)
	assert.Empty(t, changes.take())
	e.provider.SetPending(false)
	e.provider.SetVerdict("dc1", "manual:a", StatusStandby)
	c.cycle(ctx)
	assert.Equal(t, Decision{Answer: StatusStandby}, decision(t, c, "job"))
}

func TestConsumerLatePendingNotifiesBeforeNextBatch(t *testing.T) {
	e := newTestEndpoint(t, NewMemoryProvider())
	clock := newFakeClock()
	c, changes := newTestConsumer(t, e, clock)
	e.provider.SetPending(true)
	beforeNext := make(chan []string, 1)
	e.startWith(providerFunc(func(req *Request) (Reply, bool) {
		switch e.provider.Calls() {
		case 0:
			clock.Advance(2 * time.Second) // The first reply crosses the deadline.
		case 1:
			beforeNext <- changes.take()
		}
		return e.provider.HandleOwnership(req)
	}))
	const units = 1000
	for i := range units {
		id := fmt.Sprintf("manual:%04d", i)
		c.Set(id, testUnit(id))
	}
	clock.Advance(NoAnswerGrace - time.Second)
	c.cycle(context.Background())
	require.Greater(t, e.provider.Calls(), 1)
	first := <-beforeNext
	require.NotEmpty(t, first)
	for _, change := range first {
		require.True(t, strings.HasSuffix(change, " collect=true pending"), "first batch reported %s", change)
	}
	assert.Equal(t, units, len(first)+len(changes.take()), "one notification per job")
}

func TestConsumerPendingRecheck(t *testing.T) {
	e := newTestEndpoint(t, NewMemoryProvider())
	e.provider.SetPending(true)
	e.start()
	clock := newFakeClock()
	c, _ := newTestConsumer(t, e, clock)
	ctx := context.Background()
	// More than one request, but only one early cycle.
	for i := range 1000 {
		id := fmt.Sprintf("manual:%04d", i)
		c.Set(id, testUnit(id))
	}
	c.cycle(ctx)
	require.Greater(t, e.provider.Calls(), 1)
	require.Equal(t, MinRenew, c.nextWait(clock.Now()))
	clock.Advance(MinRenew / 2)
	c.Set("extra", testUnit("manual:extra"))
	c.cycle(ctx)
	assert.Equal(t, MinRenew/2, c.nextWait(clock.Now()), "a new job cannot postpone the recheck")
	clock.Advance(MinRenew / 2)
	c.cycle(ctx)
	assert.Equal(t, DefaultRenew, c.nextWait(clock.Now()), "repeated pending uses the usual cadence")
	e.provider.SetPending(false)
	clock.Advance(DefaultRenew)
	c.cycle(ctx)
	require.Equal(t, Decision{Collect: true, Answer: StatusOwned}, decision(t, c, "extra"))
	e.provider.SetPending(true)
	clock.Advance(DefaultRenew)
	c.cycle(ctx)
	assert.Equal(t, MinRenew, c.nextWait(clock.Now()), "a restarted coordinator can need a new decision")
	e.stop()
	c.cycle(ctx)
	assert.Equal(t, DefaultRenew, c.nextWait(clock.Now()), "do not accelerate retries during an outage")
}

func TestConsumerPartialRenewalRefreshesOnlyAnsweredUnits(t *testing.T) {
	e := newTestEndpoint(t, NewMemoryProvider())
	e.provider.SetPending(true)
	e.startWith(providerFunc(func(req *Request) (Reply, bool) {
		reply, ok := e.provider.HandleOwnership(req)
		e.provider.SetFail(true) // Only the first batch gets a reply.
		return reply, ok
	}))
	clock := newFakeClock()
	c, _ := newTestConsumer(t, e, clock)
	for i := range 1000 {
		id := fmt.Sprintf("manual:%04d", i)
		c.Set(id, testUnit(id))
	}
	clock.Advance(NoAnswerGrace - time.Second)
	c.cycle(context.Background())
	require.True(t, c.outage)
	require.Greater(t, e.provider.Calls(), 1)
	clock.Advance(time.Second)
	c.cycle(context.Background())
	var pending, collecting int
	for i := range 1000 {
		switch d := decision(t, c, fmt.Sprintf("manual:%04d", i)); d {
		case Decision{Answer: StatusPending}:
			pending++
		case Decision{Answer: StatusNone, Collect: true}:
			collecting++
		default:
			t.Fatalf("unexpected decision %+v", d)
		}
	}
	assert.Positive(t, pending)
	assert.Positive(t, collecting)
}

func TestConsumerIgnoresAnswerForRemovedUnit(t *testing.T) {
	e := newTestEndpoint(t, NewMemoryProvider())
	c, _ := newTestConsumer(t, e, newFakeClock())
	unit := testUnit("manual:a")
	c.Set("old", unit)
	e.startWith(providerFunc(func(req *Request) (Reply, bool) {
		// The same ID reappears after the last holder leaves, with the old call in flight.
		c.Remove("old")
		c.Set("new", unit)
		return e.provider.HandleOwnership(req)
	}))
	c.cycle(context.Background())
	require.False(t, c.outage)
	assert.Equal(t, Decision{Answer: StatusNone}, decision(t, c, "new"))
}

func TestConsumerKeepsStateWhileUnreachable(t *testing.T) {
	e := newTestEndpoint(t, NewMemoryProvider())
	e.provider.SetVerdict("dc1", "manual:b", StatusStandby)
	e.start()
	clock := newFakeClock()
	c, changes := newTestConsumer(t, e, clock)

	c.Set("owned", testUnit("manual:a"))
	c.Set("standby", testUnit("manual:b"))
	c.cycle(context.Background())
	changes.take()

	e.stop()
	for range 3 {
		clock.Advance(NoAnswerGrace)
		c.cycle(context.Background())
	}
	assert.Equal(t, Decision{Collect: true, Answer: StatusOwned}, decision(t, c, "owned"))
	assert.Equal(t, Decision{Collect: false, Answer: StatusStandby}, decision(t, c, "standby"))
	assert.Empty(t, changes.take())

	// A failing provider is the same as an unreachable one.
	e.provider.SetFail(true)
	e.start()
	c.cycle(context.Background())
	assert.Equal(t, Decision{Collect: false, Answer: StatusStandby}, decision(t, c, "standby"))

	e.provider.SetFail(false)
	e.provider.SetVerdict("dc1", "manual:b", StatusOwned)
	c.cycle(context.Background())
	assert.Equal(t, Decision{Collect: true, Answer: StatusOwned}, decision(t, c, "standby"))
}

func TestConsumerInvalidUnitIsNotSent(t *testing.T) {
	e := newTestEndpoint(t, NewMemoryProvider())
	e.start()
	clock := newFakeClock()
	c, _ := newTestConsumer(t, e, clock)

	bad := testUnit("manual:a")
	bad.Module = ""
	assert.Equal(t, Decision{Collect: true, Answer: StatusInvalidUnit}, c.Set("bad", bad))
	assert.Equal(t, Decision{Collect: true, Answer: StatusInvalidUnit}, decision(t, c, "bad"))
	c.cycle(context.Background())
	assert.Zero(t, e.provider.Calls(), "nothing to send")

	// Fixing the unit sends it.
	c.Set("bad", testUnit("manual:a"))
	c.cycle(context.Background())
	assert.Equal(t, Decision{Collect: true, Answer: StatusOwned}, decision(t, c, "bad"))
}

func TestConsumerSplitsLargeUnitSets(t *testing.T) {
	e := newTestEndpoint(t, NewMemoryProvider())
	e.start()
	clock := newFakeClock()
	c, _ := newTestConsumer(t, e, clock)

	// About 300 bytes per item: several requests per cycle.
	const units = 1000
	for i := range units {
		u := testUnit(fmt.Sprintf("manual:%s-%04d", strings.Repeat("u", 100), i))
		u.Job = strings.Repeat("j", 120)
		c.Set(fmt.Sprintf("j%04d", i), u)
	}
	c.cycle(context.Background())
	assert.Greater(t, e.provider.Calls(), 3)
	assert.Len(t, e.provider.Leases(), units)
	for i := range units {
		require.Equal(t, Decision{Collect: true, Answer: StatusOwned}, decision(t, c, fmt.Sprintf("j%04d", i)))
	}
}

func TestConsumerRenewInterval(t *testing.T) {
	tests := map[string]struct {
		lease, renew time.Duration
		want         time.Duration
	}{
		"provider default":     {lease: DefaultLease, renew: DefaultRenew, want: DefaultRenew},
		"below the minimum":    {lease: DefaultLease, renew: 100 * time.Millisecond, want: MinRenew},
		"above half the lease": {lease: DefaultLease, renew: 20 * time.Second, want: 15 * time.Second},
		"lease at the minimum": {lease: MinLease, renew: 1500 * time.Millisecond, want: MinRenew},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			p := NewMemoryProvider()
			p.SetTiming(tc.lease, tc.renew)
			e := newTestEndpoint(t, p)
			e.start()
			clock := newFakeClock()
			c, _ := newTestConsumer(t, e, clock)
			c.Set("j1", testUnit("manual:a"))
			c.cycle(context.Background())
			assert.Equal(t, tc.want, c.nextWait(clock.Now()))
		})
	}
}

func TestConsumerNextWait(t *testing.T) {
	p := NewMemoryProvider()
	p.SetTiming(4*time.Minute, 2*time.Minute)
	e := newTestEndpoint(t, p)
	e.start()
	clock := newFakeClock()
	c, _ := newTestConsumer(t, e, clock)
	c.Set("j1", testUnit("manual:a"))
	c.cycle(context.Background())
	require.Equal(t, 2*time.Minute, c.nextWait(clock.Now()))

	// The renew interval counts from the start of a cycle, so a long cycle
	// does not stretch the time between two renewals of a unit.
	started := clock.Now()
	clock.Advance(30 * time.Second)
	assert.Equal(t, 90*time.Second, c.nextWait(started))
	clock.Advance(3 * time.Minute)
	assert.Equal(t, time.Duration(0), c.nextWait(started))

	// A unit added while the provider is down collects when its grace runs
	// out, not at the next renewal two minutes later.
	e.stop()
	c.Set("j2", testUnit("manual:b"))
	c.cycle(context.Background())
	started = clock.Now()
	clock.Advance(NoAnswerGrace - 10*time.Second)
	assert.Equal(t, 10*time.Second, c.nextWait(started))

	clock.Advance(10 * time.Second)
	started = clock.Now()
	c.cycle(context.Background())
	assert.Equal(t, Decision{Collect: true, Answer: StatusNone}, decision(t, c, "j2"))
	assert.Equal(t, 2*time.Minute, c.nextWait(started))
}

func TestConsumerRunDoesNotReleaseOnShutdown(t *testing.T) {
	e := newTestEndpoint(t, NewMemoryProvider())
	e.start()
	c, changes := newTestConsumer(t, e, newFakeClock())
	c.Set("j1", testUnit("manual:a"))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	require.Eventually(t, func() bool { return len(e.provider.Leases()) == 1 }, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return len(changes.take()) > 0 }, 5*time.Second, 10*time.Millisecond)

	// A unit added while running is sent without waiting for the renewal.
	c.Set("j2", testUnit("manual:b"))
	require.Eventually(t, func() bool { return len(e.provider.Leases()) == 2 }, 2*time.Second, 10*time.Millisecond)

	cancel()
	<-done
	assert.Len(t, e.provider.Leases(), 2)
}

// TestConsumerSlots connects one more consumer than the consumer plugins of
// a host and keeps every session open while all of them renew.
func TestConsumerSlots(t *testing.T) {
	const consumers = 9
	e := newTestEndpoint(t, NewMemoryProvider())
	e.start()
	clock := newFakeClock()

	cs := make([]*Consumer, consumers)
	for i := range cs {
		cs[i], _ = newTestConsumer(t, e, clock)
		cs[i].Set("j", testUnit(fmt.Sprintf("manual:%d", i)))
		cs[i].cycle(context.Background())
	}
	var wg sync.WaitGroup
	for range 3 {
		for _, c := range cs {
			wg.Go(func() { c.cycle(context.Background()) })
		}
		wg.Wait()
	}
	for i, c := range cs {
		assert.Equal(t, Decision{Collect: true, Answer: StatusOwned}, decision(t, c, "j"), "consumer %d", i)
		assert.False(t, c.outage, "consumer %d", i)
	}
	assert.Equal(t, consumers*4, e.provider.Calls())
	assert.Len(t, e.provider.Leases(), consumers)
}

func mutedLogger() *logger.Logger {
	l := logger.New()
	l.Mute()
	return l
}

// shortTempDir is a per-test run directory. t.TempDir() follows $TMPDIR,
// which on macOS can push a socket path past the sun_path limit.
func shortTempDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return t.TempDir()
	}
	dir, err := os.MkdirTemp("/tmp", "nd_own_")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

type providerFunc func(*Request) (Reply, bool)

func (f providerFunc) HandleOwnership(req *Request) (Reply, bool) { return f(req) }

func TestConsumerTreatsContractViolationsAsUnreachable(t *testing.T) {
	e := newTestEndpoint(t, nil)
	e.startWith(providerFunc(func(req *Request) (Reply, bool) {
		return Reply{ProviderInstance: 1, Lease: DefaultLease, Renew: DefaultRenew}, true // no statuses
	}))
	c, _ := newTestConsumer(t, e, newFakeClock())
	c.Set("j1", testUnit("manual:a"))
	c.cycle(context.Background())
	assert.True(t, c.outage)
	assert.Equal(t, Decision{Collect: false, Answer: StatusNone}, decision(t, c, "j1"))
}

// OnChange carries no decision: a job moved to another unit while Run
// delivers changes reads its current decision, not the one of the unit it
// left.
func TestConsumerChangeDuringMove(t *testing.T) {
	e := newTestEndpoint(t, NewMemoryProvider())
	e.provider.SetVerdict("dc1", "manual:a", StatusStandby)
	e.provider.SetVerdict("dc1", "manual:b", StatusStandby)
	e.start()

	var armed atomic.Bool
	blocked, unblock := make(chan struct{}), make(chan struct{})
	changed := make(chan string, 16)
	c, err := NewConsumer(ConsumerConfig{RunDir: e.runDir, AuthToken: testToken, Name: "go.d", Log: mutedLogger(),
		OnChange: func(key string) {
			if key == "k1" && armed.CompareAndSwap(true, false) {
				close(blocked)
				<-unblock
			}
			changed <- key
		}})
	require.NoError(t, err)
	t.Cleanup(c.closeClient)

	// The test goroutine plays the jobs: it calls Set and reads a decision
	// when told it changed.
	view := map[string]Decision{}
	view["k1"] = c.Set("k1", testUnit("manual:a"))
	view["k2"] = c.Set("k2", testUnit("manual:a"))
	view["k3"] = c.Set("k3", testUnit("manual:b"))
	c.cycle(context.Background())
	readChanges := func() {
		for {
			select {
			case key := <-changed:
				view[key], _ = c.Decision(key)
			default:
				return
			}
		}
	}
	readChanges()

	armed.Store(true)
	e.provider.SetVerdict("dc1", "manual:a", StatusOwned)
	done := make(chan struct{})
	go func() { c.cycle(context.Background()); close(done) }()
	<-blocked
	view["k2"] = c.Set("k2", testUnit("manual:b"))
	close(unblock)
	<-done
	readChanges()

	for _, key := range []string{"k1", "k2", "k3"} {
		assert.Equal(t, decision(t, c, key), view[key], key)
	}
	assert.Equal(t, Decision{Collect: false, Answer: StatusStandby}, view["k2"])
}

// A job that moves to another unit does not take its collecting state along:
// it does not collect the new unit yet.
func TestConsumerMoveResetsCollecting(t *testing.T) {
	e := newTestEndpoint(t, NewMemoryProvider())
	e.start()
	c, _ := newTestConsumer(t, e, newFakeClock())

	c.Set("j1", testUnit("manual:a"))
	c.SetCollecting("j1", true)
	c.cycle(context.Background())
	c.Set("j1", testUnit("manual:b"))
	c.cycle(context.Background())

	leases := e.provider.Leases()
	require.Len(t, leases, 1)
	assert.Equal(t, testUnit("manual:b"), leases[0].Unit)
	assert.False(t, leases[0].Collecting)
}

// A unit reports the job with the smallest key, whatever order its jobs were
// added in, and the first node a job knows in key order: a job that does not
// know its node yet does not hide another job's node. When jobs leave or move,
// the unit keeps its answer and collecting state.
func TestConsumerReportsSmallestKeyJob(t *testing.T) {
	jobUnit := func(job string, node byte) Unit {
		return Unit{ID: "manual:database", Group: "dc1", Module: "mysql", Job: job, NodeID: [16]byte{node}}
	}
	withNode := func(u Unit, node byte) Unit {
		u.NodeID = [16]byte{node}
		return u
	}
	tests := map[string]struct {
		add    []Unit // jobs in the order they are added; the key is the job name
		change func(c *Consumer)
		left   string // the job the change takes from the unit, if any
		want   Unit
	}{
		"jobs added in key order": {
			add:  []Unit{jobUnit("a", 1), jobUnit("b", 2)},
			want: jobUnit("a", 1),
		},
		"jobs added in reverse key order": {
			add:  []Unit{jobUnit("b", 2), jobUnit("a", 1)},
			want: jobUnit("a", 1),
		},
		"the reported job is set again": {
			add:    []Unit{jobUnit("a", 1), jobUnit("b", 2)},
			change: func(c *Consumer) { c.Set("b", jobUnit("b", 2)) },
			want:   jobUnit("a", 1),
		},
		"the reported job is removed": {
			add:    []Unit{jobUnit("c", 3), jobUnit("a", 1), jobUnit("b", 2)},
			change: func(c *Consumer) { c.Remove("a") },
			left:   "a",
			want:   jobUnit("b", 2),
		},
		"the reported job moves to another unit": {
			add:    []Unit{jobUnit("c", 3), jobUnit("a", 1), jobUnit("b", 2)},
			change: func(c *Consumer) { c.Set("a", testUnit("manual:other")) },
			left:   "a",
			want:   jobUnit("b", 2),
		},
		"another job is removed": {
			add:    []Unit{jobUnit("c", 3), jobUnit("a", 1), jobUnit("b", 2)},
			change: func(c *Consumer) { c.Remove("c") },
			left:   "c",
			want:   jobUnit("a", 1),
		},
		"the reported job does not know its node": {
			add:  []Unit{jobUnit("b", 2), jobUnit("a", 0)},
			want: withNode(jobUnit("a", 0), 2),
		},
		"a job that does not know its node joins": {
			add:    []Unit{jobUnit("b", 2)},
			change: func(c *Consumer) { c.Set("a", jobUnit("a", 0)) },
			want:   withNode(jobUnit("a", 0), 2),
		},
		"the reported job learns its node": {
			add:    []Unit{jobUnit("b", 2), jobUnit("a", 0)},
			change: func(c *Consumer) { c.Set("a", jobUnit("a", 1)) },
			want:   jobUnit("a", 1),
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			e := newTestEndpoint(t, NewMemoryProvider())
			e.start()
			clock := newFakeClock()
			e.provider.SetClock(clock.Now)
			c, changes := newTestConsumer(t, e, clock)

			for _, u := range test.add {
				c.Set(u.Job, u)
				c.SetCollecting(u.Job, true)
			}
			c.cycle(context.Background())
			changes.take()

			if test.change != nil {
				test.change(c)
				c.cycle(context.Background())
			}

			remaining := slices.DeleteFunc(changes.take(), func(change string) bool {
				return test.left != "" && strings.HasPrefix(change, test.left+" ")
			})
			assert.Empty(t, remaining, "the remaining jobs' answer changed")
			var got []Lease
			for _, lease := range e.provider.Leases() {
				if lease.Unit.ID == "manual:database" {
					got = append(got, lease)
				}
			}
			assert.Equal(t, []Lease{{
				ConsumerID:   c.ID(),
				ConsumerName: "go.d",
				Unit:         test.want,
				Group:        "dc1",
				Collecting:   true,
				Expires:      clock.Now().Add(DefaultLease),
			}}, got)
			for _, u := range test.add {
				if u.Job != test.left {
					assert.Equal(t, Decision{Collect: true, Answer: StatusOwned}, decision(t, c, u.Job))
				}
			}
		})
	}
}

// A provider with another token, for example one left from a previous Agent
// run, rejects the handshake. The consumer must reconnect once the right
// provider listens.
func TestConsumerRetriesAfterAuthFailure(t *testing.T) {
	runDir := shortTempDir(t)
	wrong := NewServer(runDir, testToken+1, NewMemoryProvider(), mutedLogger())
	done := make(chan error, 1)
	go func() { done <- wrong.Run() }()
	<-wrong.Listening()

	c, err := NewConsumer(ConsumerConfig{RunDir: runDir, AuthToken: testToken, Name: "go.d", Log: mutedLogger()})
	require.NoError(t, err)
	t.Cleanup(c.closeClient)
	c.Set("j1", testUnit("manual:a"))
	c.cycle(context.Background())
	assert.True(t, c.outage)
	wrong.Stop()
	require.NoError(t, <-done)

	e := &testEndpoint{t: t, runDir: runDir, provider: NewMemoryProvider()}
	t.Cleanup(e.stop)
	e.start()
	c.cycle(context.Background())
	assert.False(t, c.outage)
	assert.Equal(t, Decision{Collect: true, Answer: StatusOwned}, decision(t, c, "j1"))
}

func TestNewConsumerName(t *testing.T) {
	tests := map[string]struct {
		name    string
		wantErr bool
	}{
		"plugin name":  {name: "go.d"},
		"longest name": {name: strings.Repeat("n", 64)},
		"empty":        {name: "", wantErr: true},
		"too long":     {name: strings.Repeat("n", 65), wantErr: true},
		"NUL in name":  {name: "go\x00d", wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c, err := NewConsumer(ConsumerConfig{Name: tc.name})
			assert.Equal(t, tc.wantErr, err != nil, "err = %v", err)
			if err == nil {
				assert.NotZero(t, c.ID())
			}
		})
	}
}

// lockedBuffer is a log sink safe for the consumer's goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestConsumerUncoordinatedLogNamesJob(t *testing.T) {
	e := newTestEndpoint(t, NewMemoryProvider())
	e.start()
	clock := newFakeClock()
	var out lockedBuffer
	c, err := NewConsumer(ConsumerConfig{
		RunDir:    e.runDir,
		AuthToken: testToken,
		Name:      "go.d",
		Log:       logger.NewWithWriter(&out),
		now:       clock.Now,
	})
	require.NoError(t, err)
	t.Cleanup(c.closeClient)

	c.Set("j1", testUnit("manual:a"))
	e.provider.SetVerdict("dc1", "manual:a", StatusNoGroup)
	c.cycle(context.Background())

	require.Equal(t, Decision{Collect: true, Answer: StatusNoGroup}, decision(t, c, "j1"))
	assert.Contains(t, out.String(), "snmp/job-a")
}
