// SPDX-License-Identifier: GPL-3.0-or-later

package ownersvc

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// testService returns a service whose clock is under the test's control.
func testService(t *testing.T) (*Service, *testClock) {
	t.Helper()
	clock := &testClock{now: testStart}
	s := New(Endpoint{}, logger.New())
	s.now = clock.Now
	s.start = testStart
	return s, clock
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// testRuntime stands in for a group runtime: at every notification it reads its units and publishes the answer
// decide gives each of them.
type testRuntime struct {
	reg     *Registration
	clock   *testClock
	decide  func(Unit) ownership.Status
	wake    chan struct{}
	done    chan struct{}
	mu      sync.Mutex
	decided int
}

func startRuntime(t *testing.T, s *Service, clock *testClock, group string, decide func(Unit) ownership.Status) *testRuntime {
	t.Helper()
	rt := &testRuntime{clock: clock, decide: decide, wake: make(chan struct{}, 1), done: make(chan struct{})}
	rt.reg = s.Register(group, func() {
		select {
		case rt.wake <- struct{}{}:
		default:
		}
	})
	go rt.run()
	t.Cleanup(rt.stop)
	return rt
}

func (rt *testRuntime) run() {
	for {
		select {
		case <-rt.done:
			return
		case <-rt.wake:
			rt.publish()
		}
	}
}

func (rt *testRuntime) publish() {
	units := rt.reg.Units(rt.clock.Now())
	answers := make(map[string]ownership.Status, len(units.Units))
	for _, u := range units.Units {
		answers[u.ID] = rt.decide(u)
	}
	rt.reg.Publish(units.Version, answers)
	rt.mu.Lock()
	rt.decided++
	rt.mu.Unlock()
}

func (rt *testRuntime) stop() {
	select {
	case <-rt.done:
	default:
		close(rt.done)
	}
	rt.reg.Close()
}

func owned(Unit) ownership.Status { return ownership.StatusOwned }

func renewal(group, id string) ownership.Item {
	return ownership.Item{Unit: ownership.Unit{ID: id, Group: group, Module: "snmp", Job: "job-" + id}}
}

func release(group, id string) ownership.Item {
	return ownership.Item{Release: true, Unit: ownership.Unit{ID: id, Group: group}}
}

func ask(t *testing.T, s *Service, consumer uint64, items ...ownership.Item) []ownership.Status {
	t.Helper()
	reply, ok := s.HandleOwnership(&ownership.Request{ConsumerID: consumer, ConsumerName: "test", Items: items})
	require.True(t, ok)
	assert.NotZero(t, reply.ProviderInstance)
	assert.Equal(t, ownership.DefaultLease, reply.Lease)
	assert.Equal(t, ownership.DefaultRenew, reply.Renew)
	return reply.Statuses
}

func TestServiceRouting(t *testing.T) {
	tests := map[string]struct {
		groups []string
		after  time.Duration
		items  []ownership.Item
		want   []ownership.Status
	}{
		"unknown group at start": {
			items: []ownership.Item{renewal("dc1", "manual:a")},
			want:  []ownership.Status{ownership.StatusPending},
		},
		"unknown group after the start window": {
			after: undecidedGrace,
			items: []ownership.Item{renewal("dc1", "manual:a")},
			want:  []ownership.Status{ownership.StatusNoGroup},
		},
		"empty group without groups after the start window": {
			after: undecidedGrace,
			items: []ownership.Item{renewal("", "manual:a")},
			want:  []ownership.Status{ownership.StatusNoGroup},
		},
		"empty group with several groups": {
			groups: []string{"dc1", "dc2"},
			items:  []ownership.Item{renewal("", "manual:a")},
			want:   []ownership.Status{ownership.StatusNoGroup},
		},
		"empty group with the only group": {
			groups: []string{"dc1"},
			after:  undecidedGrace,
			items:  []ownership.Item{renewal("", "manual:a")},
			want:   []ownership.Status{ownership.StatusOwned},
		},
		"known group": {
			groups: []string{"dc1", "dc2"},
			after:  undecidedGrace,
			items:  []ownership.Item{renewal("dc2", "manual:a"), renewal("dc3", "manual:b")},
			want:   []ownership.Status{ownership.StatusOwned, ownership.StatusNoGroup},
		},
		"invalid unit": {
			groups: []string{"dc1"},
			items:  []ownership.Item{renewal("dc1", "bad")},
			want:   []ownership.Status{ownership.StatusInvalidUnit},
		},
		"release of a unit never held": {
			groups: []string{"dc1"},
			items:  []ownership.Item{release("dc1", "manual:a")},
			want:   []ownership.Status{ownership.StatusReleased},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			s, clock := testService(t)
			for _, g := range tc.groups {
				startRuntime(t, s, clock, g, owned)
			}
			clock.Add(tc.after)
			assert.Equal(t, tc.want, ask(t, s, 1, tc.items...))
		})
	}
}

func TestServiceAnswersFromThePublishedDecision(t *testing.T) {
	s, clock := testService(t)
	var mu sync.Mutex
	verdict := ownership.StatusStandby
	rt := startRuntime(t, s, clock, "dc1", func(Unit) ownership.Status {
		mu.Lock()
		defer mu.Unlock()
		return verdict
	})

	// A new unit is decided before its first answer.
	assert.Equal(t, []ownership.Status{ownership.StatusStandby}, ask(t, s, 1, renewal("dc1", "manual:a")))

	// A renewal that changes nothing is answered from the latest publication without waiting for one.
	mu.Lock()
	verdict = ownership.StatusOwned
	mu.Unlock()
	assert.Equal(t, []ownership.Status{ownership.StatusStandby}, ask(t, s, 1, renewal("dc1", "manual:a")))
	rt.publish()
	assert.Equal(t, []ownership.Status{ownership.StatusOwned}, ask(t, s, 1, renewal("dc1", "manual:a")))
}

func TestServiceAnswersPendingWithoutADecision(t *testing.T) {
	s, _ := testService(t)
	// A runtime that never publishes: the request waits answerWait at most, then the new unit is pending.
	reg := s.Register("dc1", func() {})
	defer reg.Close()
	begin := time.Now()
	assert.Equal(t, []ownership.Status{ownership.StatusPending}, ask(t, s, 1, renewal("dc1", "manual:a")))
	assert.GreaterOrEqual(t, time.Since(begin), answerWait)
}

func TestServiceUnits(t *testing.T) {
	s, clock := testService(t)
	rt := startRuntime(t, s, clock, "dc1", owned)
	node := [16]byte{7}

	a := renewal("dc1", "manual:a")
	aOther := renewal("", "manual:a") // the empty group is the only group: the same unit
	aOther.Unit.Job = "other"
	aOther.Unit.NodeID = node
	ask(t, s, 1, a, renewal("dc1", "manual:b"))
	clock.Add(time.Second)
	ask(t, s, 2, aOther)

	units := rt.reg.Units(clock.Now())
	assert.Equal(t, []Unit{
		{ID: "manual:a", Consumers: 2, Module: "snmp", Job: "other", Node: node},
		{ID: "manual:b", Consumers: 1, Module: "snmp", Job: "job-manual:b"},
	}, units.Units)
	assert.Equal(t, []string{"manual:a", "manual:b"}, units.IDs())
	assert.Equal(t, testStart.Add(ownership.DefaultLease), units.NextExpiry)

	// One consumer's release keeps the unit; the last one's removes it.
	assert.Equal(t, []ownership.Status{ownership.StatusReleased}, ask(t, s, 2, release("", "manual:a")))
	assert.Equal(t, []string{"manual:a", "manual:b"}, rt.reg.Units(clock.Now()).IDs())
	ask(t, s, 1, release("dc1", "manual:a"))
	assert.Equal(t, []string{"manual:b"}, rt.reg.Units(clock.Now()).IDs())

	// An unrenewed lease ends.
	clock.Add(ownership.DefaultLease)
	assert.Equal(t, Units{Version: rt.reg.Units(clock.Now()).Version, Units: []Unit{}}, rt.reg.Units(clock.Now()))
}

// A unit the group's peer unit list cannot carry is refused, so a member never holds a unit list it cannot advertise.
func TestServiceRefusesUnitsPeersCannotCarry(t *testing.T) {
	s, clock := testService(t)
	rt := startRuntime(t, s, clock, "dc1", owned)

	full := make([]ownership.Item, peer.MaxUnits)
	for i := range full {
		full[i] = renewal("dc1", fmt.Sprintf("manual:%05d", i))
	}
	for i, st := range ask(t, s, 1, full...) {
		require.Equal(t, ownership.StatusOwned, st, "unit %d", i)
	}

	invalid := ownership.StatusInvalidUnit
	assert.Equal(t, []ownership.Status{invalid}, ask(t, s, 2, renewal("dc1", "manual:\xff")), "not UTF-8")
	assert.Equal(t, []ownership.Status{invalid}, ask(t, s, 2, renewal("dc1", "manual:extra")), "over the limit")
	assert.Equal(t, []ownership.Status{ownership.StatusOwned}, ask(t, s, 2, full[0]), "a unit the group holds")
	assert.Len(t, rt.reg.Units(clock.Now()).Units, peer.MaxUnits)

	// Room made by a release takes a new unit.
	ask(t, s, 1, release("dc1", "manual:00001"))
	assert.Equal(t, []ownership.Status{ownership.StatusOwned}, ask(t, s, 2, renewal("dc1", "manual:extra")))
	assert.Len(t, rt.reg.Units(clock.Now()).Units, peer.MaxUnits)

	// Room made by leases that ended takes a new unit before the runtime reads its units again.
	clock.Add(ownership.DefaultLease)
	assert.Equal(t, []ownership.Status{ownership.StatusOwned}, ask(t, s, 2, renewal("dc1", "manual:after-expiry")))
	assert.Equal(t, []string{"manual:after-expiry"}, rt.reg.Units(clock.Now()).IDs())
}

func TestServiceVersionFollowsUnitsAndNodes(t *testing.T) {
	s, clock := testService(t)
	reg := s.Register("dc1", func() {})
	defer reg.Close()
	// Answers are published up front so requests do not wait.
	reg.Publish(1<<62, nil)
	version := func() uint64 { return reg.Units(clock.Now()).Version }

	v0 := version()
	ask(t, s, 1, renewal("dc1", "manual:a"))
	v1 := version()
	assert.Greater(t, v1, v0, "a new unit")
	ask(t, s, 1, renewal("dc1", "manual:a"))
	assert.Equal(t, v1, version(), "a plain renewal")
	withNode := renewal("dc1", "manual:a")
	withNode.Unit.NodeID = [16]byte{1}
	ask(t, s, 1, withNode)
	v2 := version()
	assert.Greater(t, v2, v1, "a node change")
	ask(t, s, 2, renewal("dc1", "manual:a"))
	assert.Equal(t, v2, version(), "a second consumer of the unit")
}

func TestServiceRuntimeReplacement(t *testing.T) {
	s, clock := testService(t)
	clock.Add(undecidedGrace) // past the start window
	rt := startRuntime(t, s, clock, "dc1", owned)
	assert.Equal(t, []ownership.Status{ownership.StatusOwned}, ask(t, s, 1, renewal("dc1", "manual:a")))

	// While no runtime runs, the group's consumers are pending and keep their leases.
	rt.stop()
	assert.Equal(t, []ownership.Status{ownership.StatusPending, ownership.StatusPending},
		ask(t, s, 1, renewal("dc1", "manual:a"), renewal("", "manual:b")))

	// The next runtime finds the leases.
	next := startRuntime(t, s, clock, "dc1", owned)
	assert.Equal(t, []string{"manual:a", "manual:b"}, next.reg.Units(clock.Now()).IDs())
	// The replaced registration no longer affects the group.
	rt.reg.Publish(1<<62, map[string]ownership.Status{"manual:a": ownership.StatusStandby})
	rt.reg.Close()
	next.publish()
	assert.Equal(t, []ownership.Status{ownership.StatusOwned}, ask(t, s, 1, renewal("dc1", "manual:a")))

	// A group gone for longer than the grace is unknown, and its consumers end with the answer.
	next.stop()
	clock.Add(undecidedGrace)
	assert.Equal(t, []ownership.Status{ownership.StatusNoGroup}, ask(t, s, 1, renewal("dc1", "manual:a")))
	s.mu.Lock()
	_, held := s.leases[leaseKey{consumer: 1, spelling: "dc1", unit: "manual:a"}]
	s.mu.Unlock()
	assert.False(t, held)
}

func TestServiceEmptyGroupMovesWithTheOnlyGroup(t *testing.T) {
	s, clock := testService(t)
	clock.Add(undecidedGrace)
	first := startRuntime(t, s, clock, "dc1", owned)
	ask(t, s, 1, renewal("", "manual:a"))
	assert.Equal(t, []string{"manual:a"}, first.reg.Units(clock.Now()).IDs())

	// The only group is renamed: the empty group follows it at the next renewal.
	first.stop()
	clock.Add(undecidedGrace)
	second := startRuntime(t, s, clock, "dc2", owned)
	assert.Equal(t, []ownership.Status{ownership.StatusOwned}, ask(t, s, 1, renewal("", "manual:a")))
	assert.Equal(t, []string{"manual:a"}, second.reg.Units(clock.Now()).IDs())
	s.mu.Lock()
	assert.Len(t, s.leases, 1)
	s.mu.Unlock()
}

func TestServiceSweep(t *testing.T) {
	s, clock := testService(t)
	clock.Add(undecidedGrace)
	rt := startRuntime(t, s, clock, "dc1", owned)
	ask(t, s, 1, renewal("dc1", "manual:a"))
	rt.stop()

	// Within the grace, the stopped group keeps its leases.
	s.sweep()
	s.mu.Lock()
	assert.Len(t, s.leases, 1)
	s.mu.Unlock()

	clock.Add(ownership.DefaultLease)
	s.sweep()
	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Empty(t, s.leases)
	assert.Empty(t, s.groups)
}

type fakeServer struct {
	err       error
	listening chan struct{}
	stopped   chan struct{}
	once      sync.Once
}

func (f *fakeServer) Run() error {
	if f.err != nil {
		return f.err
	}
	close(f.listening)
	<-f.stopped
	return nil
}

func (f *fakeServer) Stop()                      { f.once.Do(func() { close(f.stopped) }) }
func (f *fakeServer) Listening() <-chan struct{} { return f.listening }

func TestServiceRun(t *testing.T) {
	t.Run("no group, no endpoint", func(t *testing.T) {
		s, _ := testService(t)
		s.newServer = func(Endpoint, ownership.Provider, *logger.Logger) server {
			t.Error("an endpoint was opened without a group")
			return &fakeServer{err: errors.New("unexpected")}
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		s.Run(ctx)
	})
	t.Run("serves from the first group", func(t *testing.T) {
		s, _ := testService(t)
		var mu sync.Mutex
		var servers []*fakeServer
		s.newServer = func(Endpoint, ownership.Provider, *logger.Logger) server {
			mu.Lock()
			defer mu.Unlock()
			f := &fakeServer{listening: make(chan struct{}), stopped: make(chan struct{})}
			servers = append(servers, f)
			return f
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { s.Run(ctx); close(done) }()

		reg := s.Register("dc1", func() {})
		select {
		case <-s.Listening():
		case <-time.After(5 * time.Second):
			t.Fatal("the endpoint did not open")
		}
		// The endpoint outlives the group, so its consumers are told the group is gone.
		reg.Close()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not return")
		}
		mu.Lock()
		defer mu.Unlock()
		require.Len(t, servers, 1)
		select {
		case <-servers[0].stopped:
		default:
			t.Error("the endpoint was not stopped")
		}
	})
	t.Run("endpoint error", func(t *testing.T) {
		s := New(Endpoint{Err: errors.New("no invocation ID")}, logger.New())
		s.newServer = func(Endpoint, ownership.Provider, *logger.Logger) server {
			t.Error("an endpoint was opened without its token")
			return &fakeServer{err: errors.New("unexpected")}
		}
		s.Register("dc1", func() {})
		s.Run(context.Background()) // returns at once
	})
}
