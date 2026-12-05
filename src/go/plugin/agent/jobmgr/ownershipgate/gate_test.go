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

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/stretchr/testify/require"
)

type fakeConsumer struct {
	mu         sync.Mutex
	keys       map[string]ownership.Unit
	decisions  map[string]ownership.Decision // by unit ID
	collecting map[string]bool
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

func sharedPostimage(status dyncfg.Status) *dyncfg.GraphConfig {
	return &dyncfg.GraphConfig{
		Status:  status.String(),
		Payload: []byte("name: job\nmodule: test\nha:\n  name: a\n"),
	}
}

func commitJobChange(t *testing.T, run *Run, id string, postimage *dyncfg.GraphConfig) {
	t.Helper()
	commit, err := run.PrepareJobChange(id, postimage)
	require.NoError(t, err)
	commit()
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
	gate, err := NewWithConsumer("go.d", consumer, nil)
	require.NoError(t, err)
	clock := &testClock{
		now: time.Unix(1000, 0),
	}
	gate.now = clock.Now
	return gate, consumer, clock
}

func TestGateRegistrationFollowsJobLifecycle(t *testing.T) {
	gate, consumer, _ := newTestGate(t)
	run := gate.NewRun()

	require.False(t, run.Collects("job", unit("a")), "an unregistered job does not collect")
	require.False(t, run.Wait("job", unit("a")))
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

	tests := map[string]*dyncfg.GraphConfig{
		"disabled":   sharedPostimage(dyncfg.StatusDisabled),
		"removed":    nil,
		"not shared": {Status: dyncfg.StatusAccepted.String(), Payload: []byte("name: job\nmodule: test\n")},
	}
	for name, postimage := range tests {
		t.Run(name, func(t *testing.T) {
			run.Wait("job", unit("a"))
			commitJobChange(t, run, "job", sharedPostimage(dyncfg.StatusRunning))
			keys, _ := consumer.state()
			require.Equal(t, []string{"job"}, keys)
			commitJobChange(t, run, "job", postimage)
			keys, _ = consumer.state()
			require.Empty(t, keys)
		})
	}
}

func TestGateUnregisteredJobChangeIsFree(t *testing.T) {
	gate, consumer, _ := newTestGate(t)
	run := gate.NewRun()
	postimage := &dyncfg.GraphConfig{
		Status:  dyncfg.StatusRunning.String(),
		Payload: []byte("name: job\nmodule: test\n"),
	}
	allocs := testing.AllocsPerRun(100, func() {
		commit, err := run.PrepareJobChange("job", postimage)
		require.NoError(t, err)
		commit()
	})
	require.Zero(t, allocs, "a job change of an unregistered job allocates nothing")
	keys, _ := consumer.state()
	require.Empty(t, keys)
}

func TestGateIgnoresRetiredRun(t *testing.T) {
	gate, consumer, _ := newTestGate(t)
	old := gate.NewRun()
	old.Wait("job", unit("a"))
	consumer.set("manual:a", true)
	old.Installed("job")

	current := gate.NewRun()
	_, collecting := consumer.state()
	require.Equal(t, map[string]bool{"job": false}, collecting, "a new run has no installed runtime yet")

	old.Installed("job")
	old.Remove("job")
	old.Wait("other", unit("b"))
	commitJobChange(t, old, "job", nil)
	keys, collecting := consumer.state()
	require.Equal(t, []string{"job"}, keys)
	require.Equal(t, map[string]bool{"job": false}, collecting)

	require.True(t, current.Collects("job", unit("a")), "the kept registration serves the new run")
}

func TestGateReloadReconciliation(t *testing.T) {
	tests := map[string]struct {
		arrive  time.Duration // when the job reaches the new run; 0: never
		wantKey bool
	}{
		"kept job arrives within the bound": {arrive: ReloadReconcileGrace / 2, wantKey: true},
		"dropped job":                       {wantKey: false},
		"late job loses its unit":           {arrive: ReloadReconcileGrace + time.Second, wantKey: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			gate, consumer, clock := newTestGate(t)
			run := gate.NewRun()
			run.Wait("job", unit("a"))
			run.Wait("stays", unit("b"))
			commitJobChange(t, run, "stays", sharedPostimage(dyncfg.StatusRunning))

			next := gate.NewRun()
			commitJobChange(t, next, "stays", sharedPostimage(dyncfg.StatusRunning))
			arrive := func() {
				if next.Collects("job", unit("a")) {
					return
				}
				next.Wait("job", unit("a"))
				commitJobChange(t, next, "job", sharedPostimage(dyncfg.StatusAccepted))
			}
			if test.arrive != 0 && test.arrive < ReloadReconcileGrace {
				clock.advance(test.arrive)
				arrive()
			}
			clock.advance(ReloadReconcileGrace)
			gate.reconcile()
			keys, _ := consumer.state()
			require.Contains(t, keys, "stays")
			if test.arrive > ReloadReconcileGrace {
				require.NotContains(t, keys, "job", "the bound releases a job that has not arrived")
				arrive()
			}
			keys, _ = consumer.state()
			require.Equal(t, test.wantKey, slices.Contains(keys, "job"))
		})
	}
}

// TestGateDecidingReadKeepsRegistration covers a reload sweep that runs
// between a job's deciding read and the apply of its installation.
func TestGateDecidingReadKeepsRegistration(t *testing.T) {
	tests := map[string]struct {
		read    func(run *Run) bool
		wantKey bool
	}{
		"deciding read": {read: func(run *Run) bool { return run.Decide("job", unit("a")) }, wantKey: true},
		"advisory read": {read: func(run *Run) bool { return run.Collects("job", unit("a")) }},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			gate, consumer, clock := newTestGate(t)
			run := gate.NewRun()
			run.Wait("job", unit("a"))
			consumer.set("manual:a", true)

			next := gate.NewRun()
			require.True(t, test.read(next))
			clock.advance(ReloadReconcileGrace)
			gate.reconcile()
			next.Installed("job")
			keys, collecting := consumer.state()
			if !test.wantKey {
				require.Empty(t, keys, "an advisory read does not keep the registration")
				return
			}
			require.Equal(t, []string{"job"}, keys)
			require.Equal(t, map[string]bool{"job": true}, collecting)
		})
	}
}

func TestGateChecksJobsThatStopCollecting(t *testing.T) {
	gate, consumer, _ := newTestGate(t)
	run := gate.NewRun()
	checker := &recordingChecker{}
	run.Bind(checker)
	run.Wait("lost", unit("a"))
	run.Wait("granted", unit("b"))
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
	gate, consumer, _ := newTestGate(t)
	run := gate.NewRun()
	u := unit("a")
	u.Group = "g"
	run.Wait("job", u)
	consumer.mu.Lock()
	defer consumer.mu.Unlock()
	require.Equal(t, ownership.Unit{
		ID:     "manual:a",
		Group:  "g",
		Module: "go.d/test",
		Job:    "a",
	}, consumer.keys["job"])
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
				go run.Wait("warn", unit("warn"))
			},
			warns: true,
		},
		"registered unit becomes uncoordinated": {
			uncoordinated: func(t *testing.T, gate *Gate, run *Run, consumer *fakeConsumer) {
				consumer.set("manual:warn", true)
				require.True(t, run.Wait("warn", unit("warn")))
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
			gate, err := NewWithConsumer("go.d", consumer, logger.NewWithWriter(writer))
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); gate.Run(ctx) }()
			defer func() { close(writer.release); cancel(); <-done }()
			run := gate.NewRun()
			checker := &recordingChecker{}
			run.Bind(checker)
			consumer.set("manual:lost", true)
			require.True(t, run.Wait("lost", unit("lost")))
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
	require.True(t, run.Wait("long", long))
	require.Contains(t, out.String(), "collects without coordination")
	require.Contains(t, out.String(), "job must be 1 to 255 bytes")
}
