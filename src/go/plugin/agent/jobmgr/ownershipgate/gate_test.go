// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipgate

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/stretchr/testify/require"
)

type fakeConsumer struct {
	mu         sync.Mutex
	keys       map[string]ownership.Unit
	decisions  map[string]ownership.Decision // by unit ID
	collecting map[string]bool
	sets       int
}

func newFakeConsumer() *fakeConsumer {
	return &fakeConsumer{
		keys:       make(map[string]ownership.Unit),
		decisions:  make(map[string]ownership.Decision),
		collecting: make(map[string]bool),
	}
}

func (f *fakeConsumer) Set(key string, u ownership.Unit) ownership.Decision {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys[key] = u
	f.sets++
	return f.decisions[u.ID]
}

func (f *fakeConsumer) SetCollecting(key string, collecting bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.collecting[key] = collecting
}

func (f *fakeConsumer) Remove(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.keys, key)
	delete(f.collecting, key)
}

func (f *fakeConsumer) Decision(key string) (ownership.Decision, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.keys[key]
	if !ok {
		return ownership.Decision{}, false
	}
	return f.decisions[u.ID], true
}

func (f *fakeConsumer) Run(ctx context.Context) { <-ctx.Done() }

func (f *fakeConsumer) set(unitID string, collect bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.decisions[unitID] = ownership.Decision{
		Collect: collect,
		Answer:  ownership.StatusStandby,
	}
}

func (f *fakeConsumer) state() (keys []string, collecting map[string]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for key := range f.keys {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys, maps.Clone(f.collecting)
}

type recordingChecker struct {
	mu     sync.Mutex
	checks []string
}

func (c *recordingChecker) CheckOwnership(_ context.Context, id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checks = append(c.checks, id)
	return nil
}

func (c *recordingChecker) count(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, check := range c.checks {
		if check == id {
			n++
		}
	}
	return n
}

func (c *recordingChecker) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Sorted(slices.Values(c.checks))
}

func unit(name string) ownershipunit.Unit {
	return ownershipunit.Unit{
		ID: "manual:" + name,
		Label: ownershipunit.Label{
			Plugin: "go.d",
			Module: "test",
			Job:    name,
		},
	}
}

// wait registers unit as the job's held claim and commits its standby wait.
func wait(run *Run, id string, u ownershipunit.Unit) bool {
	run.Reconcile(id, u, "config-"+id, false)
	return run.Wait(id, u)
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

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTestGate(t *testing.T) (*Gate, *fakeConsumer, *testClock) {
	t.Helper()
	consumer := newFakeConsumer()
	clock := &testClock{
		now: time.Unix(1000, 0),
	}
	gate, err := NewWithConsumer(Config{
		PluginName: "go.d",
		Now:        clock.Now,
	}, consumer)
	require.NoError(t, err)
	return gate, consumer, clock
}

func TestGateRegistrationFollowsClaim(t *testing.T) {
	gate, consumer, _ := newTestGate(t)
	run := gate.NewRun()

	require.False(t, run.Collects("job", unit("a")), "an unregistered job does not collect")
	require.False(t, run.Wait("job", unit("a")), "a wait with no claim does not collect")
	require.False(t, wait(run, "job", unit("a")))
	consumer.set("manual:a", true)
	require.True(t, run.Collects("job", unit("a")))
	require.False(t, run.Collects("job", unit("b")), "a job registered with another unit does not collect")
	collect, registered := run.Granted("job")
	require.Equal(t, [2]bool{true, true}, [2]bool{collect, registered})

	run.Installed("job")
	keys, collecting := consumer.state()
	require.Equal(t, []string{"job"}, keys)
	require.Equal(t, map[string]bool{"job": true}, collecting)
	run.Stopped("job")
	_, collecting = consumer.state()
	require.Equal(t, map[string]bool{"job": false}, collecting)

	tests := map[string]func(){
		"release":                       func() { run.Release("job") },
		"dormant claim on another unit": func() { run.Reconcile("job", unit("b"), "config-job", true) },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			wait(run, "job", unit("a"))
			change()
			keys, _ := consumer.state()
			require.Empty(t, keys)
		})
	}
}

func TestGateReconcileSetsState(t *testing.T) {
	gate, consumer, clock := newTestGate(t)
	run := gate.NewRun()

	run.Reconcile("job", unit("a"), "config-1", true)
	require.Empty(t, gate.Claims(), "a dormant claim does not register a unit")

	run.Reconcile("job", unit("a"), "config-1", false)
	run.Installed("job")
	sets := consumer.sets
	run.Reconcile("job", unit("a"), "config-1", false)
	run.Reconcile("job", unit("a"), "config-2", false)
	require.Equal(t, sets, consumer.sets, "the same unit is not set again")
	_, collecting := consumer.state()
	require.Equal(t, map[string]bool{"job": true}, collecting, "the installed runtime keeps reporting")

	run.Reconcile("job", unit("a"), "config-2", true)
	deadline := clock.Now().Add(DormantClaimGrace)
	clock.advance(time.Second)
	run.Reconcile("job", unit("a"), "config-2", true)
	want := map[string]Claim{"job": {
		Unit:     unit("a"),
		Claimant: "config-2",
		Deadline: deadline,
	}}
	require.Equal(t, want, gate.Claims(), "a dormant claim keeps its first deadline")

	run.Reconcile("job", unit("b"), "c3", false)
	keys, collecting := consumer.state()
	require.Equal(t, []string{"job"}, keys)
	require.Equal(t, "manual:b", consumer.keys["job"].ID, "the claim moved to the other unit")
	require.Equal(t, map[string]bool{"job": false}, collecting)

	clock.advance(2 * DormantClaimGrace)
	gate.expire()
	require.Len(t, gate.Claims(), 1, "a held claim has no deadline")

	run.Reconcile("job", unit("b"), "c3", true)
	clock.advance(DormantClaimGrace)
	gate.expire()
	require.Empty(t, gate.Claims())
	run.Reconcile("job", unit("b"), "c3", true)
	require.Empty(t, gate.Claims(), "an expired dormant claim is not registered again")
}

// TestGateInstalledChecksAnsweredStandby covers a job whose dormant claim
// ends after its deciding read while another job keeps the unit registered.
// A standby answer before the installation applies notifies only the other
// job, so the installation's own report must check the job.
func TestGateInstalledChecksAnsweredStandby(t *testing.T) {
	gate, consumer, clock := newTestGate(t)
	run := gate.NewRun()
	checker := &recordingChecker{}
	run.Bind(checker)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); gate.Run(ctx) }()
	defer func() { cancel(); <-done }()

	a := unit("a")
	wait(run, "keeper", a)
	consumer.set("manual:a", true)
	run.Reconcile("job", a, "config-old", false)
	run.Reconcile("job", a, "config-old", true) // a changed configuration builds
	require.True(t, run.Decide("job", a))

	clock.advance(DormantClaimGrace)
	gate.expire()
	consumer.set("manual:a", false)
	gate.OnChange("keeper") // the consumer notifies the jobs it holds

	run.Reconcile("job", a, "config-new", false)
	run.Installed("job")
	require.Eventually(t, func() bool { return checker.count("job") > 0 }, 5*time.Second, time.Millisecond,
		"the installed job is not checked")
}

func TestGateReconcileRegistersChangedNode(t *testing.T) {
	gate, consumer, clock := newTestGate(t)
	run := gate.NewRun()
	nodeOf := func() string {
		consumer.mu.Lock()
		defer consumer.mu.Unlock()
		return uuid.UUID(consumer.keys["job"].NodeID).String()
	}
	at := func(node string) ownershipunit.Unit {
		u := unit("a")
		u.Node = node
		return u
	}
	const nodeA, nodeB, nodeC = "11111111-1111-1111-1111-111111111111",
		"22222222-2222-2222-2222-222222222222",
		"33333333-3333-3333-3333-333333333333"

	run.Reconcile("job", at(nodeA), "config-1", false)
	consumer.set("manual:a", true)
	run.Installed("job")

	run.Reconcile("job", at(nodeB), "config-2", false)
	require.Equal(t, nodeB, nodeOf(), "a held claim registers the new node")
	require.True(t, run.Collects("job", at(nodeB)), "the unit keeps its decision")
	_, collecting := consumer.state()
	require.Equal(t, map[string]bool{"job": true}, collecting, "the installed runtime keeps reporting")

	run.Reconcile("job", at(nodeC), "config-3", true)
	require.Equal(t, nodeC, nodeOf(), "a dormant claim registers the new node")
	want := map[string]Claim{"job": {
		Unit:     at(nodeC),
		Claimant: "config-3",
		Deadline: clock.Now().Add(DormantClaimGrace),
	}}
	require.Equal(t, want, gate.Claims())
}

func TestGateIgnoresRetiredRun(t *testing.T) {
	gate, consumer, _ := newTestGate(t)
	old := gate.NewRun()
	wait(old, "job", unit("a"))
	consumer.set("manual:a", true)
	old.Installed("job")

	current := gate.NewRun()
	_, collecting := consumer.state()
	require.Equal(t, map[string]bool{"job": false}, collecting, "a new run has no installed runtime yet")

	old.Installed("job")
	old.Release("job")
	wait(old, "other", unit("b"))
	keys, collecting := consumer.state()
	require.Equal(t, []string{"job"}, keys)
	require.Equal(t, map[string]bool{"job": false}, collecting)

	require.True(t, current.Collects("job", unit("a")), "the carried registration serves the new run")
}

// TestGateCarriedClaimDeadline covers registrations carried across reloads:
// each has its own deadline from its first dormant moment, a run change does
// not extend it, and the new run's claim clears it.
func TestGateCarriedClaimDeadline(t *testing.T) {
	held := func(run *Run, name string) { run.Reconcile(name, unit(name), "config-"+name, false) }
	type step struct {
		after   time.Duration // clock advance before the step
		reload  bool
		reclaim string // job whose claim the current run commits
		want    []string
	}
	tests := map[string][]step{
		"a reclaimed job keeps its unit": {
			{reload: true, want: []string{"a", "b"}},
			{after: DormantClaimGrace / 2, reclaim: "a", want: []string{"a", "b"}},
			{after: DormantClaimGrace / 2, want: []string{"a"}},
			{after: 2 * DormantClaimGrace, want: []string{"a"}},
		},
		"a second reload does not extend an absent job's bound": {
			{reload: true, want: []string{"a", "b"}},
			{after: DormantClaimGrace * 3 / 4, reload: true, reclaim: "a", want: []string{"a", "b"}},
			{after: DormantClaimGrace / 4, want: []string{"a"}},
		},
		"a job dropped at the second reload gets its own bound": {
			{reload: true, reclaim: "a", want: []string{"a", "b"}},
			{after: DormantClaimGrace / 2, reload: true, want: []string{"a", "b"}},
			{after: DormantClaimGrace / 2, want: []string{"a"}},
			{after: DormantClaimGrace / 2, want: nil},
		},
	}
	for name, steps := range tests {
		t.Run(name, func(t *testing.T) {
			gate, consumer, clock := newTestGate(t)
			run := gate.NewRun()
			held(run, "a")
			held(run, "b")
			for i, s := range steps {
				clock.advance(s.after)
				if s.reload {
					run = gate.NewRun()
				}
				if s.reclaim != "" {
					held(run, s.reclaim)
				}
				gate.expire()
				keys, _ := consumer.state()
				require.Equal(t, s.want, keys, "step %d", i)
			}
		})
	}
}

func TestGateChecksJobsThatStopCollecting(t *testing.T) {
	gate, consumer, _ := newTestGate(t)
	run := gate.NewRun()
	checker := &recordingChecker{}
	run.Bind(checker)
	wait(run, "lost", unit("a"))
	wait(run, "granted", unit("b"))
	consumer.set("manual:b", true)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); gate.Run(ctx) }()
	defer func() { cancel(); <-done }()

	notified := make(chan string, 8)
	unsubscribe := gate.SubscribeDependencies(func(kind, name string) {
		require.Equal(t, "ownership", kind)
		notified <- name
	})
	defer unsubscribe()
	for _, key := range []string{"lost", "granted", "unknown"} {
		gate.OnChange(key)
	}
	for range 3 {
		select {
		case <-notified:
		case <-time.After(5 * time.Second):
			t.Fatal("change did not notify the dependency")
		}
	}
	require.Eventually(
		t,
		func() bool { return slices.Equal(checker.snapshot(), []string{"lost"}) },
		5*time.Second,
		time.Millisecond,
		"only a registered job that does not collect is checked",
	)
}

func TestGateSubscriptionBelongsToOneRun(t *testing.T) {
	gate, _, _ := newTestGate(t)
	var first, second []string
	unsubscribeFirst := gate.SubscribeDependencies(func(_, name string) { first = append(first, name) })
	unsubscribeSecond := gate.SubscribeDependencies(func(_, name string) { second = append(second, name) })
	unsubscribeFirst()
	gate.OnChange("job")
	unsubscribeSecond()
	gate.OnChange("job")
	require.Empty(t, first)
	require.Equal(t, []string{"job"}, second)
}

func TestGateWireUnit(t *testing.T) {
	const node = "3f2504e0-4f89-11d3-9a0c-0305e82c3301"
	tests := map[string]struct {
		node string
		want ownership.Unit
	}{
		"node unknown": {
			want: ownership.Unit{ID: "manual:a", Group: "g", Module: "go.d/test", Job: "a"},
		},
		"node from configuration": {
			node: node,
			want: ownership.Unit{
				ID:     "manual:a",
				Group:  "g",
				Module: "go.d/test",
				Job:    "a",
				NodeID: [16]byte{0x3f, 0x25, 0x04, 0xe0, 0x4f, 0x89, 0x11, 0xd3, 0x9a, 0x0c, 0x03, 0x05, 0xe8, 0x2c, 0x33, 0x01},
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			gate, consumer, _ := newTestGate(t)
			run := gate.NewRun()
			u := unit("a")
			u.Group = "g"
			u.Node = test.node

			wait(run, "job", u)

			consumer.mu.Lock()
			defer consumer.mu.Unlock()
			require.Equal(t, test.want, consumer.keys["job"])
		})
	}
}

func TestGateRecheckChecksQueuedJobs(t *testing.T) {
	gate, consumer, _ := newTestGate(t)
	retired := gate.NewRun()
	run := gate.NewRun()
	checker := &recordingChecker{}
	run.Bind(checker)
	wait(run, "lost", unit("a"))
	consumer.set("manual:a", false)

	// Both notifications are queued before the worker starts, so one drain
	// sees the job both queued and dirty.
	retired.Recheck("retired-run")
	run.Recheck("unregistered", "lost")
	gate.OnChange("lost")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); gate.Run(ctx) }()
	defer func() { cancel(); <-done }()

	require.Eventually(
		t,
		func() bool { return slices.Equal(checker.snapshot(), []string{"lost", "unregistered"}) },
		5*time.Second,
		time.Millisecond,
		"queued jobs are checked once each, registered or not",
	)
}

// heldWriter blocks every write of an uncoordinated-job warning until it is
// released, like a stalled log sink.
type heldWriter struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newHeldWriter() *heldWriter {
	return &heldWriter{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (w *heldWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("collects without coordination")) {
		w.once.Do(func() { close(w.entered) })
		<-w.release
	}
	return len(p), nil
}

func (f *fakeConsumer) answer(unitID string, collect bool, answer ownership.Status) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.decisions[unitID] = ownership.Decision{
		Collect: collect,
		Answer:  answer,
	}
}

// returnsWithin reports whether fn returns within a second.
func returnsWithin(fn func()) bool {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
		return true
	case <-time.After(time.Second):
		return false
	}
}

func TestGateDiagnosticsDoNotBlockOwnershipChanges(t *testing.T) {
	tests := map[string]struct {
		// uncoordinated makes a job collect without coordination.
		uncoordinated func(t *testing.T, gate *Gate, run *Run, consumer *fakeConsumer)
		// warns reports whether the gate writes a warning about it.
		warns bool
	}{
		"job registers on an uncoordinated unit": {
			uncoordinated: func(t *testing.T, gate *Gate, run *Run, consumer *fakeConsumer) {
				consumer.answer("manual:warn", true, ownership.StatusNoGroup)
				go wait(run, "warn", unit("warn"))
			},
			warns: true,
		},
		"registered unit becomes uncoordinated": {
			uncoordinated: func(t *testing.T, gate *Gate, run *Run, consumer *fakeConsumer) {
				consumer.set("manual:warn", true)
				require.True(t, wait(run, "warn", unit("warn")))
				consumer.answer("manual:warn", true, ownership.StatusNoGroup)
				gate.OnChange("warn")
			},
			// The consumer reports the answer change; the gate's worker writes
			// nothing.
			warns: false,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			consumer := newFakeConsumer()
			writer := newHeldWriter()
			gate, err := NewWithConsumer(Config{
				PluginName: "go.d",
				Log:        logger.NewWithWriter(writer),
			}, consumer)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); gate.Run(ctx) }()
			defer func() { close(writer.release); cancel(); <-done }()
			run := gate.NewRun()
			checker := &recordingChecker{}
			run.Bind(checker)
			consumer.set("manual:lost", true)
			require.True(t, wait(run, "lost", unit("lost")))
			run.Installed("lost")

			test.uncoordinated(t, gate, run, consumer)
			if test.warns {
				select {
				case <-writer.entered:
				case <-time.After(5 * time.Second):
					t.Fatal("the gate wrote no warning")
				}
			}

			// A held warning write does not hold back ownership changes.
			consumer.set("manual:lost", false)
			require.True(t, returnsWithin(func() { gate.OnChange("lost") }), "the consumer callback blocked")
			require.Eventually(t, func() bool { return checker.count("lost") > 0 }, 5*time.Second, 5*time.Millisecond,
				"the loss check was not submitted")
			if !test.warns {
				select {
				case <-writer.entered:
					t.Fatal("the gate's worker wrote a warning")
				default:
				}
			}
		})
	}
}

// A unit the consumer cannot send collects without coordination; the gate's
// warning carries the reason, since the consumer writes none.
func TestGateWarnsWithInvalidUnitReason(t *testing.T) {
	var out bytes.Buffer
	gate, err := New(Config{
		PluginName: "go.d",
		RunDir:     t.TempDir(),
		Log:        logger.NewWithWriter(&out),
	})
	require.NoError(t, err)
	long := unit("long")
	long.Label.Job = string(bytes.Repeat([]byte("j"), 256))

	run := gate.NewRun()
	require.True(t, wait(run, "long", long))
	require.Contains(t, out.String(), "collects without coordination")
	require.Contains(t, out.String(), "job must be 1 to 255 bytes")
}
