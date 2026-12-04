// SPDX-License-Identifier: GPL-3.0-or-later

package workload

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
	"github.com/stretchr/testify/require"
)

type serviceReader struct {
	mu       sync.Mutex
	armed    bool
	arming   chan struct{}
	draining chan struct{}
	armErr   error
	stalled  bool
	batch    native.Batch
}

func newServiceReader() *serviceReader {
	return &serviceReader{
		arming:   make(chan struct{}, 1),
		draining: make(chan struct{}, 1),
	}
}

func (r *serviceReader) SetWitnessReader(reader native.ProcReader) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.armed = reader.TID != 0 && r.armErr == nil
	if reader.TID != 0 {
		select {
		case r.arming <- struct{}{}:
		default:
		}
	}
	return r.armErr
}

func (r *serviceReader) Drain() (native.Batch, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stalled {
		// An earlier producer reservation blocks the fence.
		return native.Batch{Produced: 1, More: true}, nil
	}
	if r.armed {
		select {
		case r.draining <- struct{}{}:
		default:
		}
	}
	b := r.batch
	r.batch.Events = nil
	return b, nil
}

func (r *serviceReader) put(kind native.EventKind, at uint64, loss uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	identity := native.ProcessIdentity{TGID: 7, StartBootNS: 100}
	r.batch.WitnessLoss = loss
	r.batch.Events = append(r.batch.Events,
		native.Event{Kind: native.ProcWitness, Process: identity, SubjectPID: 7, Reader: testPublisher, TimeNS: at + 1},
		native.Event{Kind: native.ProcWitness, Process: identity, SubjectPID: 7, Reader: testPublisher, TimeNS: at + 2},
		native.Event{Kind: kind, Process: identity, CgroupID: 9, TimeNS: at + 4},
	)
}

var testPublisher = native.ProcReader{PIDNamespace: 1, TID: 99}

func appSnapshot(at uint64) classification {
	return classification{
		role: "apps",
		apps: []appRow{{PID: 7, From: at, To: at + 3, ID: "worker", Name: "Worker"}},
		end:  at + 5,
	}
}

func appEnrollment(ack chan<- struct{}) classification {
	return classification{
		role:        "apps",
		readerPIDNS: testPublisher.PIDNamespace,
		readerTID:   testPublisher.TID,
		ready:       func() error { close(ack); return nil },
		retry:       func() {},
	}
}

func testFeed() (*Service, <-chan func(classification), *atomic.Int32) {
	opened := make(chan func(classification), 2)
	var closed atomic.Int32
	s := &Service{
		open: func(_ context.Context, publish func(classification), _ func(string, ...any)) (func(), error) {
			opened <- publish
			return func() { closed.Add(1) }, nil
		},
	}
	return s, opened, &closed
}

func subscribeTestReader(t *testing.T, s *Service, r *serviceReader, job string) (*Subscription, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	sub, err := s.Subscribe(ctx, r, t.Logf, job)
	require.NoError(t, err)
	return sub, startTestSubscription(t, sub, cancel)
}

func startTestSubscription(t *testing.T, sub *Subscription, cancel func()) func() {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- sub.Run() }()
	stop := sync.OnceFunc(func() {
		cancel()
		require.ErrorIs(t, ebpftest.Receive(t, done), context.Canceled)
	})
	t.Cleanup(stop)
	return stop
}

func totalFor(sub *Subscription, class ScopeClass, kind native.EventKind) uint64 {
	var total uint64
	_ = sub.Collect(func() error { return nil }, func(series Series) {
		if series.Class == class {
			total += series.Total(kind)
		}
	})
	return total
}

func hasCgroup(sub *Subscription, target string) bool {
	var found bool
	_ = sub.Collect(func() error { return nil }, func(series Series) {
		for _, label := range series.Labels {
			found = found || (label.Key == "scope_target" && label.Value == target)
		}
	})
	return found
}

func TestSharedClassificationsAfterMidScanEnrollment(t *testing.T) {
	s, opened, closed := testFeed()
	processReader := newServiceReader()
	process, stopProcess := subscribeTestReader(t, s, processReader, "process")
	publish := ebpftest.Receive(t, opened)
	ack := make(chan struct{})
	publish(appEnrollment(ack))
	ebpftest.Receive(t, ack)
	publish(classification{role: "cgroups", cgroups: []cgroupRow{{Cgroup: 9, ID: "cgroup_worker"}}})

	swapReader := newServiceReader()
	swap, stopSwap := subscribeTestReader(t, s, swapReader, "swap")
	// A timer drain after the filter was armed establishes that Run has
	// finished enrollment while the publisher still has no completed scan.
	ebpftest.Receive(t, swapReader.draining)
	require.Empty(t, opened)
	processReader.put(native.ProcessStart, 10, 0)
	swapReader.put(native.SwapRead, 10, 0)
	publish(appSnapshot(10))
	// Observing this newer metadata confirms the swap reader applied the
	// preceding apps frame before the next scan can replace it.
	publish(classification{role: "cgroups", cgroups: []cgroupRow{
		{Cgroup: 9, ID: "cgroup_worker"},
		{Cgroup: 10, ID: "cgroup_new"},
	}})
	require.Eventually(t, func() bool {
		return totalFor(process, Application, native.ProcessStart) == 1 && hasCgroup(swap, "cgroup_new")
	}, 5*time.Second, time.Millisecond)
	require.EqualValues(t, 1, totalFor(swap, Cgroup, native.SwapRead))
	require.Zero(t, totalFor(swap, Application, native.SwapRead))

	// This subscriber processes a complete subsequent scan independently.
	processReader.put(native.ProcessStart, 20, 1)
	swapReader.put(native.SwapRead, 20, 0)
	publish(appSnapshot(20))
	require.Eventually(t, func() bool {
		return totalFor(process, Cgroup, native.ProcessStart) == 2 && totalFor(swap, Application, native.SwapRead) == 1
	}, 5*time.Second, time.Millisecond)
	require.EqualValues(t, 2, totalFor(swap, Cgroup, native.SwapRead))

	stopProcess()
	require.Zero(t, closed.Load())
	swapReader.put(native.SwapWrite, 30, 0)
	publish(appSnapshot(30))
	require.Eventually(t, func() bool {
		return totalFor(swap, Application, native.SwapWrite) == 1
	}, 5*time.Second, time.Millisecond)
	stopSwap()
	require.EqualValues(t, 1, closed.Load())

	_, stopReplacement := subscribeTestReader(t, s, newServiceReader(), "process")
	ebpftest.Receive(t, opened)
	stopReplacement()
	require.EqualValues(t, 2, closed.Load())
}

func TestConcurrentSubscriptionsShareOwnershipAndIsolateAStalledFence(t *testing.T) {
	s, opened, closed := testFeed()
	processReader, swapReader := newServiceReader(), newServiceReader()
	processReader.stalled = true
	type started struct {
		sub    *Subscription
		cancel func()
		err    error
	}
	start := make(chan struct{})
	launch := func(reader *serviceReader, job string) <-chan started {
		result := make(chan started, 1)
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		go func() {
			<-start
			sub, err := s.Subscribe(ctx, reader, t.Logf, job)
			result <- started{sub: sub, cancel: cancel, err: err}
		}()
		return result
	}
	processStarted, swapStarted := launch(processReader, "process"), launch(swapReader, "swap")
	close(start)
	process, swap := ebpftest.Receive(t, processStarted), ebpftest.Receive(t, swapStarted)
	require.NoError(t, process.err)
	require.NoError(t, swap.err)
	stopProcess := startTestSubscription(t, process.sub, process.cancel)
	stopSwap := startTestSubscription(t, swap.sub, swap.cancel)
	publish := ebpftest.Receive(t, opened)
	require.Empty(t, opened)

	ack := make(chan struct{})
	publish(appEnrollment(ack))
	ebpftest.Receive(t, ack)
	for _, at := range []uint64{10, 20, 30} {
		swapReader.put(native.SwapRead, at, 0)
		publish(appSnapshot(at))
		require.Eventually(t, func() bool {
			return totalFor(swap.sub, Application, native.SwapRead) == at/10
		}, 5*time.Second, time.Millisecond)
	}
	var stopped sync.WaitGroup
	for _, stop := range []func(){process.cancel, swap.cancel} {
		stopped.Go(stop)
	}
	stopped.Wait()
	stopProcess()
	stopSwap()
	require.EqualValues(t, 1, closed.Load())
}

func TestSupportedReaderCanAcknowledgeAnExistingPublisher(t *testing.T) {
	s, opened, _ := testFeed()
	first := newServiceReader()
	first.armErr = errors.ErrUnsupported
	subscribeTestReader(t, s, first, "process")
	publish := ebpftest.Receive(t, opened)
	ack := make(chan struct{})
	publish(appEnrollment(ack))
	ebpftest.Receive(t, first.arming)
	select {
	case <-ack:
		t.Fatal("an unsupported reader acknowledged the publisher")
	default:
	}

	reader := newServiceReader()
	swap, _ := subscribeTestReader(t, s, reader, "swap")
	ebpftest.Receive(t, ack)
	reader.put(native.SwapRead, 10, 0)
	publish(appSnapshot(10))
	require.Eventually(t, func() bool {
		return totalFor(swap, Application, native.SwapRead) == 1
	}, 5*time.Second, time.Millisecond)
}

func TestTemporaryWitnessErrorRetriesWithoutDisconnectingPeer(t *testing.T) {
	s, opened, _ := testFeed()
	processReader := newServiceReader()
	process, _ := subscribeTestReader(t, s, processReader, "process")
	publish := ebpftest.Receive(t, opened)
	ack := make(chan struct{})
	reconnect := make(chan struct{}, 1)
	enrollment := appEnrollment(ack)
	enrollment.retry = func() { reconnect <- struct{}{} }
	publish(enrollment)
	ebpftest.Receive(t, ack)

	swapReader := newServiceReader()
	swapReader.armErr = errors.New("temporary witness update failure")
	swap, _ := subscribeTestReader(t, s, swapReader, "swap")
	ebpftest.Receive(t, swapReader.arming)
	swapReader.mu.Lock()
	swapReader.armErr = nil
	swapReader.mu.Unlock()

	processReader.put(native.ProcessStart, 10, 0)
	publish(appSnapshot(10))
	ebpftest.Receive(t, swapReader.draining)
	require.Eventually(t, func() bool {
		return totalFor(process, Application, native.ProcessStart) == 1
	}, 5*time.Second, time.Millisecond)
	swapReader.put(native.SwapRead, 20, 0)
	publish(appSnapshot(20))
	publish(classification{role: "cgroups", cgroups: []cgroupRow{{Cgroup: 9, ID: "retry_marker"}}})
	require.Eventually(t, func() bool { return hasCgroup(swap, "retry_marker") }, 5*time.Second, time.Millisecond)
	require.Zero(t, totalFor(swap, Application, native.SwapRead))
	swapReader.put(native.SwapRead, 30, 0)
	publish(appSnapshot(30))
	require.Eventually(t, func() bool {
		return totalFor(swap, Application, native.SwapRead) == 1
	}, 5*time.Second, time.Millisecond)
	require.Empty(t, reconnect)
}

func TestCompletedAppsScanSurvivesDisconnectBeforeDelivery(t *testing.T) {
	for _, tt := range []struct {
		name      string
		reconnect bool
	}{
		{name: "disconnect"},
		{name: "reconnect", reconnect: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, opened, _ := testFeed()
			reader := newServiceReader()
			sub, err := s.Subscribe(t.Context(), reader, t.Logf, "process")
			require.NoError(t, err)
			t.Cleanup(sub.remove)
			publish := ebpftest.Receive(t, opened)
			ack := make(chan struct{})
			publish(appEnrollment(ack))
			sub.update()
			ebpftest.Receive(t, ack)
			reader.put(native.ProcessStart, 10, 0)
			publish(appSnapshot(10))
			publish(classification{role: "apps", closed: true})
			if tt.reconnect {
				otherReader := newServiceReader()
				other, err := s.Subscribe(t.Context(), otherReader, t.Logf, "swap")
				require.NoError(t, err)
				t.Cleanup(other.remove)
				ack := make(chan struct{})
				publish(appEnrollment(ack))
				other.update()
				ebpftest.Receive(t, ack)
				otherReader.put(native.SwapRead, 20, 0)
				publish(appSnapshot(20))
				other.update()
				require.EqualValues(t, 1, totalFor(other, Application, native.SwapRead))
			}
			sub.update()
			require.EqualValues(t, 1, totalFor(sub, Application, native.ProcessStart))
		})
	}
}

func TestMissedAppsScanDoesNotChargeItsEventsToALaterAssignment(t *testing.T) {
	s, opened, _ := testFeed()
	reader := newServiceReader()
	sub, err := s.Subscribe(t.Context(), reader, t.Logf, "swap")
	require.NoError(t, err)
	t.Cleanup(sub.remove)
	publish := ebpftest.Receive(t, opened)
	ack := make(chan struct{})
	publish(appEnrollment(ack))
	publish(classification{role: "cgroups", cgroups: []cgroupRow{{Cgroup: 9, ID: "worker"}}})
	sub.update()
	ebpftest.Receive(t, ack)

	reader.put(native.SwapRead, 10, 0)
	publish(appSnapshot(10))
	reader.put(native.SwapRead, 20, 0)
	m := appSnapshot(20)
	m.apps[0].ID, m.apps[0].Name = "changed", "Changed"
	publish(m)
	sub.update()
	require.EqualValues(t, 1, totalFor(sub, Application, native.SwapRead))
	require.EqualValues(t, 2, totalFor(sub, Cgroup, native.SwapRead))
}

func TestAppRetirementDoesNotChargeUnverifiedEvents(t *testing.T) {
	for _, reconnect := range []bool{false, true} {
		name := "disconnect"
		if reconnect {
			name = "reconnect"
		}
		t.Run(name, func(t *testing.T) {
			s, opened, _ := testFeed()
			reader := newServiceReader()
			slow, err := s.Subscribe(t.Context(), reader, t.Logf, "process")
			require.NoError(t, err)
			t.Cleanup(slow.remove)
			publish := ebpftest.Receive(t, opened)
			ack := make(chan struct{})
			publish(appEnrollment(ack))
			slow.update()
			ebpftest.Receive(t, ack)

			worker := native.ProcessIdentity{TGID: 7, StartBootNS: 100}
			exitID := native.ExitIdentity{Sequence: 1}
			reader.put(native.ProcessStart, 10, 0)
			reader.batch.Events = append(reader.batch.Events,
				native.Event{Kind: native.TaskExit, Process: worker, ExitID: exitID, TimeNS: 14})
			publish(appSnapshot(10))
			slow.update()
			require.EqualValues(t, 1, totalFor(slow, Application, native.ProcessStart))
			require.EqualValues(t, 1, totalFor(slow, Application, native.TaskExit))

			publish(classification{role: "apps", closed: true})
			if reconnect {
				otherReader := newServiceReader()
				other, err := s.Subscribe(t.Context(), otherReader, t.Logf, "swap")
				require.NoError(t, err)
				t.Cleanup(other.remove)
				ack := make(chan struct{})
				publish(appEnrollment(ack))
				other.update()
				ebpftest.Receive(t, ack)
				otherReader.put(native.SwapRead, 20, 0)
				m := appSnapshot(20)
				m.apps[0].ID, m.apps[0].Name = "changed", "Changed"
				publish(m)
				other.update()
				require.EqualValues(t, 1, totalFor(other, Application, native.SwapRead))
			}

			reader.put(native.ProcessStart, 30, 0)
			reader.batch.Events = append(reader.batch.Events,
				native.Event{Kind: native.TaskRelease, Process: worker, ExitID: exitID, TimeNS: 34})
			slow.update()
			var starts, releases uint64
			require.NoError(t, slow.Collect(func() error { return nil }, func(series Series) {
				if series.Class == Application {
					starts += series.Total(native.ProcessStart)
					releases += series.Total(native.TaskRelease)
				}
			}))
			require.EqualValues(t, 1, releases, "the release belongs to the previously verified exit")
			require.EqualValues(t, 1, starts, "the event after the retired scan has no verified classification")
		})
	}
}

func TestCompletedCgroupScanSurvivesDisconnectBeforeDelivery(t *testing.T) {
	for _, reconnect := range []bool{false, true} {
		name := "disconnect"
		if reconnect {
			name = "reconnect"
		}
		t.Run(name, func(t *testing.T) {
			s, opened, _ := testFeed()
			reader := newServiceReader()
			sub, err := s.Subscribe(t.Context(), reader, t.Logf, "process")
			require.NoError(t, err)
			t.Cleanup(sub.remove)
			publish := ebpftest.Receive(t, opened)

			exitID := native.ExitIdentity{Sequence: 1}
			reader.batch.Events = []native.Event{{Kind: native.TaskExit, CgroupID: 9, ExitID: exitID}}
			sub.runtime.drainAvailable()
			publish(classification{role: "cgroups", cgroups: []cgroupRow{{Cgroup: 9, ID: "first"}}})
			publish(classification{role: "cgroups", closed: true})
			if reconnect {
				publish(classification{role: "cgroups", cgroups: []cgroupRow{{Cgroup: 10, ID: "next"}}})
			}
			sub.update()

			// A release after withdrawal still belongs to the scope in which
			// its exit was observed, even when the kernel only reports root.
			reader.batch.Events = []native.Event{{Kind: native.TaskRelease, CgroupID: 1, ExitID: exitID}}
			sub.runtime.drainAvailable()
			var exits, releases uint64
			require.NoError(t, sub.Collect(func() error { return nil }, func(series Series) {
				if series.Class != Cgroup {
					return
				}
				for _, label := range series.Labels {
					if label.Key == "scope_target" && label.Value == "first" {
						exits = series.Total(native.TaskExit)
						releases = series.Total(native.TaskRelease)
					}
				}
			}))
			require.EqualValues(t, 1, exits)
			require.EqualValues(t, 1, releases)
			require.False(t, hasCgroup(sub, "first"))
			require.Equal(t, reconnect, hasCgroup(sub, "next"))
		})
	}
}
