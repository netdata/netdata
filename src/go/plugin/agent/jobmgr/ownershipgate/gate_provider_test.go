// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipgate

import (
	"context"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/stretchr/testify/require"
)

// TestGateFollowsProvider runs the gate's own consumer against a provider
// over the platform transport.
func TestGateFollowsProvider(t *testing.T) {
	const token = 0x5eed
	runDir := shortRunDir(t)
	log := logger.New()
	log.Mute()

	provider := ownership.NewMemoryProvider()
	provider.SetTiming(2*time.Second, time.Second)
	provider.SetGroups("dc1")
	provider.SetVerdict("dc1", "manual:a", ownership.StatusStandby)
	server := ownership.NewServer(runDir, token, provider, log)
	served := make(chan error, 1)
	go func() { served <- server.Run() }()
	select {
	case <-server.Listening():
	case err := <-served:
		t.Fatalf("provider stopped before listening: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("provider not listening after 10s")
	}
	defer func() { server.Stop(); require.NoError(t, <-served) }()

	gate, err := New(Config{
		PluginName: "go.d",
		RunDir:     runDir,
		AuthToken:  token,
		Log:        log,
	})
	require.NoError(t, err)
	run := gate.NewRun()
	checker := &recordingChecker{}
	run.Bind(checker)
	// OnChange carries no decision: the callback reads the job's current one.
	// The decision stays standby until the grant, so a notification read as
	// collect was delivered after the grant.
	granted := make(chan bool, 16)
	defer gate.SubscribeDependencies(func(_, name string) {
		if name == "job" {
			d, _ := gate.consumer.Decision(name)
			granted <- d.Collect
		}
	})()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); gate.Run(ctx) }()
	defer func() { cancel(); <-done }()

	waitDecision := func(want ownership.Status) {
		t.Helper()
		require.Eventually(t, func() bool {
			d, ok := gate.consumer.Decision("job")
			return ok && d.Answer == want
		}, 10*time.Second, 10*time.Millisecond, "decision answer %s", want)
	}

	require.False(t, wait(run, "job", unit("a")), "no answer yet")
	waitDecision(ownership.StatusStandby)
	require.False(t, run.Collects("job", unit("a")))

	provider.SetVerdict("dc1", "manual:a", ownership.StatusOwned)
	waitDecision(ownership.StatusOwned)
	require.True(t, run.Collects("job", unit("a")))
	require.Eventually(t, func() bool {
		for {
			select {
			case collect := <-granted:
				if collect {
					return true
				}
			default:
				return false
			}
		}
	}, 5*time.Second, time.Millisecond, "a grant wakes the job")

	run.Installed("job")
	require.Eventually(t, func() bool {
		leases := provider.Leases()
		return len(leases) == 1 && leases[0].Collecting
	}, 10*time.Second, 10*time.Millisecond, "the provider learns the job collects")

	checked := checker.count("job") // checks of the first standby answer
	provider.SetVerdict("dc1", "manual:a", ownership.StatusStandby)
	require.Eventually(
		t,
		func() bool { return checker.count("job") > checked },
		10*time.Second,
		10*time.Millisecond,
		"a loss checks the job",
	)
}

// TestGateChecksInstallAfterDormantExpiry covers a dormant claim that ends
// between a build's deciding read and the apply of its installation: the
// installing commit registers the unit again, undecided, and the first
// standby answer checks the job on its lane.
func TestGateChecksInstallAfterDormantExpiry(t *testing.T) {
	const token = 0x5eed
	runDir := shortRunDir(t)
	log := logger.New()
	log.Mute()

	provider := ownership.NewMemoryProvider()
	provider.SetTiming(2*time.Second, time.Second)
	provider.SetGroups("dc1")
	held := &heldProvider{
		MemoryProvider: provider,
	}
	server := ownership.NewServer(runDir, token, held, log)
	served := make(chan error, 1)
	go func() { served <- server.Run() }()
	select {
	case <-server.Listening():
	case err := <-served:
		t.Fatalf("provider stopped before listening: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("provider not listening after 10s")
	}
	defer func() { held.release(); server.Stop(); require.NoError(t, <-served) }()

	clock := &testClock{
		now: time.Unix(1000, 0),
	}
	gate, err := New(Config{
		PluginName: "go.d",
		RunDir:     runDir,
		AuthToken:  token,
		Log:        log,
		Now:        clock.Now,
	})
	require.NoError(t, err)
	run := gate.NewRun()
	checker := &recordingChecker{}
	run.Bind(checker)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); gate.Run(ctx) }()
	defer func() { cancel(); <-done }()

	a := unit("a")
	run.Reconcile("job", a, "config-old", false)
	require.Eventually(t, func() bool { return run.Decide("job", a) }, 10*time.Second, 10*time.Millisecond,
		"the unit is owned")

	// A changed configuration builds while the claim is dormant; its deciding
	// read sees the owned unit.
	run.Reconcile("job", a, "config-old", true)
	require.True(t, run.Decide("job", a))

	// The deadline passes before the installation applies.
	clock.advance(DormantClaimGrace)
	gate.expire()
	_, _, _, registered := run.Claim("job")
	require.False(t, registered)
	provider.SetVerdict("dc1", "manual:a", ownership.StatusStandby)

	// The installing commit holds the claim for the new configuration. The
	// provider holds its answers until the undecided state is checked.
	held.hold()
	run.Reconcile("job", a, "config-new", false)
	run.Installed("job")
	d, ok := gate.consumer.Decision("job")
	require.True(t, ok)
	require.Equal(t, ownership.Decision{Collect: false, Answer: ownership.StatusNone}, d,
		"a fresh registration is undecided")
	require.Zero(t, checker.count("job"), "no check before an answer")
	held.release()

	require.Eventually(t, func() bool { return checker.count("job") > 0 }, 10*time.Second, 10*time.Millisecond,
		"the first standby answer checks the installed job")
	d, _ = gate.consumer.Decision("job")
	require.Equal(t, ownership.StatusStandby, d.Answer)
}

// heldProvider blocks every request that arrives while it is held, so a
// test can observe a consumer before the provider's answer.
type heldProvider struct {
	*ownership.MemoryProvider
	mu   sync.Mutex
	gate chan struct{}
}

func (p *heldProvider) hold() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.gate == nil {
		p.gate = make(chan struct{})
	}
}

func (p *heldProvider) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.gate != nil {
		close(p.gate)
		p.gate = nil
	}
}

func (p *heldProvider) HandleOwnership(req *ownership.Request) (ownership.Reply, bool) {
	p.mu.Lock()
	gate := p.gate
	p.mu.Unlock()
	if gate != nil {
		<-gate
	}
	return p.MemoryProvider.HandleOwnership(req)
}

// shortRunDir is a run directory short enough for a Unix socket path;
// t.TempDir() follows $TMPDIR, which on macOS can exceed the limit.
func shortRunDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return t.TempDir()
	}
	dir, err := os.MkdirTemp("/tmp", "nd_gate_")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// TestGateProviderLossFlowsPastHeldWarnings runs the gate's own consumer
// against a provider while every gate warning write is held: renewals go on
// and a loss reaches the job's lane.
func TestGateProviderLossFlowsPastHeldWarnings(t *testing.T) {
	const token = 0x5eed
	runDir := shortRunDir(t)
	quiet := logger.New()
	quiet.Mute()

	provider := ownership.NewMemoryProvider()
	provider.SetTiming(2*time.Second, time.Second)
	provider.SetGroups("dc1")
	server := ownership.NewServer(runDir, token, provider, quiet)
	served := make(chan error, 1)
	go func() { served <- server.Run() }()
	select {
	case <-server.Listening():
	case err := <-served:
		t.Fatalf("provider stopped before listening: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("provider not listening after 10s")
	}
	defer func() { server.Stop(); require.NoError(t, <-served) }()

	writer := newHeldWriter()
	gate, err := New(Config{
		PluginName: "go.d",
		RunDir:     runDir,
		AuthToken:  token,
		Log:        logger.NewWithWriter(writer),
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); gate.Run(ctx) }()
	defer func() { close(writer.release); cancel(); <-done }()

	run := gate.NewRun()
	checker := &recordingChecker{}
	run.Bind(checker)
	wait(run, "warn", unit("warn"))
	wait(run, "lost", unit("lost"))
	require.Eventually(t, func() bool {
		return run.Decide("warn", unit("warn")) && run.Decide("lost", unit("lost"))
	}, 10*time.Second, 5*time.Millisecond)
	run.Installed("warn")
	run.Installed("lost")

	provider.SetVerdict("dc1", "manual:warn", ownership.StatusNoGroup)
	require.Eventually(t, func() bool {
		d, ok := gate.consumer.Decision("warn")
		return ok && d.Answer == ownership.StatusNoGroup
	}, 10*time.Second, 5*time.Millisecond)
	provider.SetVerdict("dc1", "manual:lost", ownership.StatusStandby)

	require.Eventually(t, func() bool { return checker.count("lost") > 0 }, 10*time.Second, 5*time.Millisecond,
		"the loss check was not submitted")
	calls := provider.Calls()
	require.Eventually(t, func() bool { return provider.Calls() > calls }, 10*time.Second, 5*time.Millisecond,
		"renewals stopped")
	require.Len(t, provider.Leases(), 2)
}
