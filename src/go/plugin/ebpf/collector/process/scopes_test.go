// SPDX-License-Identifier: GPL-3.0-or-later

package process

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
	"github.com/stretchr/testify/require"
)

func TestAttributionAcrossExitAndPIDReuse(t *testing.T) {
	s := newScopedCounts()
	reader := native.ProcReader{PIDNamespace: 77, TID: 12}
	s.setReader(reader)
	worker := native.ProcessIdentity{TGID: 720, StartBootNS: 300}
	replacement := native.ProcessIdentity{TGID: 720, StartBootNS: 350}
	unseen := native.ProcessIdentity{TGID: 815, StartBootNS: 100}
	exit := native.ExitIdentity{CPU: 1, Sequence: 17}
	witness := func(at uint64, p native.ProcessIdentity) {
		s.receive(native.Event{Kind: native.ProcWitness, TimeNS: at, Reader: reader, SubjectPID: 7, Process: p})
		s.receive(native.Event{Kind: native.ProcWitness, TimeNS: at + 1, Reader: reader, SubjectPID: 7, Process: p})
	}
	row := func(at uint64, id string) []appRow {
		return []appRow{{PID: 7, From: at - 1, To: at + 1, ID: id, Name: id}}
	}
	add := func(kind native.EventKind, at uint64, p native.ProcessIdentity, cg uint64, pair native.ExitIdentity) {
		s.receive(native.Event{Kind: kind, TimeNS: at, Process: p, CgroupID: cg, ExitID: pair})
	}
	zero := native.ExitIdentity{}
	s.setCgroups([]cgroupRow{{Cgroup: 20, ID: "systemd_worker", Service: true}})
	add(native.ProcessStart, 1, worker, 20, zero)
	add(native.ProcessStart, 2, unseen, 20, zero)
	witness(5, worker)
	s.setApps(row(5, "worker"), 10)
	add(native.TaskExit, 11, worker, 20, exit)
	// The worker's remaining threads can be reclassified while one exited
	// thread waits for final cleanup; the new directory has the same path.
	witness(13, worker)
	s.setApps(row(13, "changed"), 16)
	s.setCgroups([]cgroupRow{{Cgroup: 30, ID: "systemd_worker", Service: true}})
	add(native.FailedCreate, 17, worker, 30, zero)
	add(native.ProcessStart, 18, replacement, 30, zero)
	witness(19, replacement)
	add(native.TaskRelease, 22, replacement, 20, exit)
	s.setApps(row(19, "replacement"), 25)
	totals := func(class scopeClass, id string, cg uint64) [5]uint64 {
		key := scopeKey{class: class, id: id, cgroupID: cg}
		if class == application {
			key.name = id
		}
		require.NotNil(t, s.series[key])
		return s.series[key].counts
	}
	require.Equal(t, [5]uint64{1, 0, 1, 1, 0}, totals(application, "worker", 0))
	require.Equal(t, [5]uint64{0, 0, 0, 0, 1}, totals(application, "changed", 0))
	require.Equal(t, [5]uint64{1, 0, 0, 0, 0}, totals(application, "replacement", 0))
	require.Equal(t, [5]uint64{2, 0, 1, 1, 0}, totals(service, "systemd_worker", 20))
	require.Equal(t, [5]uint64{1, 0, 0, 0, 1}, totals(service, "systemd_worker", 30))
	require.Empty(t, s.exits)
}

func TestIncompleteClassificationIsNeverPublished(t *testing.T) {
	packets := []string{`{"type":"cgroups","rows":[{"cgroup":1,"id":"a"}]}`, `{"type":"end"}`, `{"type":"cgroups","rows":[{"cgroup":2,"id":"b"}]}`}
	var completed []classification
	err := readClassifications(t.Context(), "cgroups", func(b []byte) (int, error) {
		if len(packets) == 0 {
			return 0, io.EOF
		}
		n := copy(b, packets[0])
		packets = packets[1:]
		return n, nil
	}, func(m classification) error { completed = append(completed, m); return nil })
	require.ErrorIs(t, err, io.EOF)
	require.Len(t, completed, 1)
	require.Equal(t, "a", completed[0].cgroups[0].ID)
}

type testScopeReader struct {
	*ebpftest.Reader[native.Snapshot]
	mu     sync.Mutex
	events []native.Event
}

func (r *testScopeReader) Drain() (native.Batch, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	events := r.events
	r.events = nil
	return native.Batch{Events: events}, nil
}
func (r *testScopeReader) SetWitnessReader(native.ProcReader) error { return nil }

func TestScopedChartsFromManagedJob(t *testing.T) {
	r := &testScopeReader{Reader: ebpftest.NewReader[native.Snapshot](t.Context())}
	c := New()
	c.CollectPIDs = true
	c.openScoped = func(bool) (native.ScopedReader, error) { return r, nil }
	messages := make(chan classification)
	c.openFeed = func(context.Context, func(string, ...any)) (*scopeFeed, error) {
		return &scopeFeed{messages, func() {}}, nil
	}
	job := ebpftest.NewJob[native.Snapshot](t, "process", c, c.UpdateEvery)
	job.Start()
	ebpftest.Receive(t, job.Run.StartupDone())
	require.NoError(t, job.Run.StartupErr())
	send := func(m classification) {
		t.Helper()
		select {
		case messages <- m:
		case <-time.After(5 * time.Second):
			t.Fatal("classification timed out")
		}
	}
	reader := native.ProcReader{PIDNamespace: 1, TID: 45}
	p := native.ProcessIdentity{TGID: 7, StartBootNS: 77}
	send(classification{role: "apps", readerPIDNS: reader.PIDNamespace, readerTID: reader.TID})
	send(classification{role: "cgroups", cgroups: []cgroupRow{{Cgroup: 12, ID: "cgroup_test", Labels: map[string]string{"container_name": "worker"}}, {Cgroup: 13, ID: "systemd_test", Service: true}}})
	r.mu.Lock()
	r.events = []native.Event{{Kind: native.ProcWitness, TimeNS: 2, Process: p, SubjectPID: 7, Reader: reader}, {Kind: native.ProcWitness, TimeNS: 3, Process: p, SubjectPID: 7, Reader: reader}, {Kind: native.ThreadStart, Process: p, TimeNS: 5, CgroupID: 12}, {Kind: native.TaskExit, TimeNS: 8, CgroupID: 13, Process: p, ExitID: native.ExitIdentity{Sequence: 1}}}
	r.mu.Unlock()
	send(classification{role: "apps", apps: []appRow{{PID: 7, From: 1, To: 4, ID: "test", Name: "Test Worker"}}, end: 9})
	// Receiving the next message establishes that the preceding scan committed.
	send(classification{role: "cgroups", cgroups: []cgroupRow{{Cgroup: 12, ID: "cgroup_test", Labels: map[string]string{"container_name": "worker"}}, {Cgroup: 13, ID: "systemd_test", Service: true}}})
	wire := job.Collect(r.Reader, ebpftest.ReadResult[native.Snapshot]{Snapshot: native.Snapshot{Threads: 1, Exited: 1}})
	for _, ctx := range []string{"system.exit", "app.ebpf_thread_start", "app.ebpf_task_released", "cgroup.thread_create", "systemd.service.task_exit"} {
		require.Contains(t, wire, "'"+ctx+"'")
	}
	require.Contains(t, wire, "'calls/s'")
	require.Contains(t, wire, "DIMENSION 'calls' 'calls' 'incremental'")
	require.Contains(t, wire, "'app_group' 'Test Worker'")
	require.Contains(t, wire, "'container_name' 'worker'")
	require.NotContains(t, wire, ".task_error'")
	job.Cleanup()
	require.EqualValues(t, 1, r.CloseCount())
}

type batchReader struct {
	native.ScopedReader
	batch native.Batch
	err   error
}

func (r *batchReader) Drain() (native.Batch, error) { return r.batch, r.err }

func TestOverloadKeepsVerifiedCgroupEventsAndInvalidatesApps(t *testing.T) {
	worker := native.ProcessIdentity{TGID: 42, StartBootNS: 77}
	observer := native.ProcReader{PIDNamespace: 1, TID: 10}
	witness := native.Event{Kind: native.ProcWitness, Process: worker, SubjectPID: 42, Reader: observer, TimeNS: 2}
	r := &batchReader{}
	state := &scopedRuntime{reader: r, counts: newScopedCounts(), warn: t.Logf}
	state.counts.setReader(observer)
	state.counts.setCgroups([]cgroupRow{{Cgroup: 19, ID: "worker"}})
	r.batch = native.Batch{Events: []native.Event{witness, witness}}
	_, err := state.drain()
	require.NoError(t, err)
	incomplete := classification{role: "apps", end: 10, apps: []appRow{{PID: 42, From: 1, To: 3, ID: "app", Name: "App"}}}
	r.batch = native.Batch{Loss: 1, Events: []native.Event{{Kind: native.ProcessStart, Process: worker, CgroupID: 19}}}
	state.classify(t.Context(), incomplete)
	require.Empty(t, state.counts.apps)
	require.EqualValues(t, 1, state.counts.cgroups[19].counts[0])
	witness.TimeNS = 12
	r.batch = native.Batch{Loss: 1, Events: []native.Event{witness, witness}}
	state.classify(t.Context(), classification{role: "apps", end: 20, apps: []appRow{{PID: 42, From: 11, To: 13, ID: "app", Name: "App"}}})
	require.NotNil(t, state.counts.apps[appImage{process: worker}])
	r.err = errors.New("scoped map read failed after ring consumption")
	_, err = state.drain()
	require.ErrorIs(t, err, r.err)
	require.Empty(t, state.counts.apps)
	require.EqualValues(t, 1, state.counts.cgroups[19].counts[0])
}

func TestScopeListenerFailureClosesReader(t *testing.T) {
	r := &testScopeReader{Reader: ebpftest.NewReader[native.Snapshot](t.Context())}
	c := New()
	c.CollectPIDs = true
	c.openScoped = func(bool) (native.ScopedReader, error) { return r, nil }
	c.openFeed = func(context.Context, func(string, ...any)) (*scopeFeed, error) {
		return nil, errors.New("address busy")
	}
	err := c.Run(t.Context(), func() { t.Fatal("ready after listen failed") })
	require.ErrorContains(t, err, "address busy")
	require.EqualValues(t, 1, r.CloseCount())
}

func TestDirectoryAliasAndStartBeforeDiscovery(t *testing.T) {
	s := newScopedCounts()
	s.receive(native.Event{Kind: native.ProcessStart, CgroupID: 80})
	s.setCgroups([]cgroupRow{{Cgroup: 80, ID: "systemd_late", Service: true}})
	require.EqualValues(t, 1, s.cgroups[80].counts[0], "the child started before the first directory snapshot")
	s.setCgroups([]cgroupRow{{Cgroup: 80, ID: "a"}, {Cgroup: 80, ID: "b"}})
	require.Nil(t, s.cgroups[80])
	s.setCgroups(nil)
}

func TestWithdrawingAmbiguousSnapshot(t *testing.T) {
	s := newScopedCounts()
	s.setCgroups([]cgroupRow{{Cgroup: 80, ID: "a"}, {Cgroup: 80, ID: "b"}})
	s.setCgroups(nil)
}

func TestWitnessLossPreservesAlreadyVerifiedRelease(t *testing.T) {
	r := &batchReader{}
	s := &scopedRuntime{reader: r, counts: newScopedCounts(), warn: t.Logf}
	worker := native.ProcessIdentity{TGID: 42, StartBootNS: 800}
	observer := native.ProcReader{PIDNamespace: 1, TID: 99}
	pair := native.ExitIdentity{Sequence: 5}
	s.counts.setReader(observer)
	s.counts.receive(native.Event{Kind: native.ProcWitness, Process: worker, SubjectPID: 42, Reader: observer, TimeNS: 2})
	s.counts.receive(native.Event{Kind: native.ProcWitness, Process: worker, SubjectPID: 42, Reader: observer, TimeNS: 3})
	s.counts.setApps([]appRow{{PID: 42, ID: "x", Name: "x", From: 1, To: 3}}, 4)
	group := s.counts.apps[appImage{process: worker}]
	s.counts.receive(native.Event{Kind: native.TaskExit, Process: worker, ExitID: pair, TimeNS: 5})
	s.counts.setApps(nil, 6)
	s.counts.receive(native.Event{Kind: native.TaskRelease, Process: worker, ExitID: pair, TimeNS: 8})
	r.batch = native.Batch{WitnessLoss: 1}
	_, err := s.drain()
	require.NoError(t, err)
	require.EqualValues(t, 1, group.counts[3])
	require.Zero(t, group.outstanding)
	require.Empty(t, s.counts.exits)
}

func TestDelayedReleaseAfterUnrelatedLoss(t *testing.T) {
	r := &batchReader{}
	s := &scopedRuntime{reader: r, counts: newScopedCounts(), warn: t.Logf}
	reader := native.ProcReader{PIDNamespace: 1, TID: 2}
	worker := native.ProcessIdentity{TGID: 7, StartBootNS: 100}
	s.counts.setReader(reader)
	for _, at := range []uint64{1, 2} {
		s.counts.receive(native.Event{Kind: native.ProcWitness, Reader: reader, SubjectPID: 7, Process: worker, TimeNS: at})
	}
	s.counts.setApps([]appRow{{PID: 7, From: 1, To: 2, ID: "worker", Name: "Worker"}}, 3)
	g := s.counts.apps[appImage{process: worker}]
	pair := native.ExitIdentity{Sequence: 4}
	s.counts.receive(native.Event{Kind: native.TaskExit, Process: worker, ExitID: pair, TimeNS: 4})
	s.counts.setApps(nil, 5)
	r.batch = native.Batch{Loss: 1, Produced: 24, Consumed: 24}
	_, err := s.drain()
	require.NoError(t, err)
	require.Equal(t, 1, g.outstanding)
	r.batch.Events = []native.Event{{Kind: native.TaskRelease, ExitID: pair, TimeNS: 7}}
	_, err = s.drain()
	require.NoError(t, err)
	require.EqualValues(t, 1, g.counts[3])
	require.Zero(t, g.outstanding)
}

func TestExecRequiresClassificationOfTheNewImage(t *testing.T) {
	s := newScopedCounts()
	reader := native.ProcReader{PIDNamespace: 10, TID: 20}
	s.setReader(reader)
	worker := native.ProcessIdentity{TGID: 7, StartBootNS: 100}
	row := func(id string, at uint64) []appRow { return []appRow{{PID: 7, From: at, To: at + 3, ID: id, Name: id}} }
	observe := func(at, image uint64) {
		s.receive(native.Event{Kind: native.ProcWitness, TimeNS: at, Process: worker, ImageID: image, Reader: reader, SubjectPID: 7})
	}
	activity := func(at, image uint64, kind native.EventKind) {
		s.receive(native.Event{Kind: kind, TimeNS: at, Process: worker, ImageID: image})
	}
	// The child's first classification follows a normal fork/exec. It claims
	// its start; subsequent calls belong to the image that actually made them.
	activity(1, 1, native.ProcessStart)
	observe(4, 2)
	observe(5, 2)
	s.setApps(row("A", 3), 7)
	activity(9, 3, native.FailedCreate)
	observe(11, 3)
	observe(12, 3)
	s.setApps(row("B", 10), 14)
	activity(16, 4, native.FailedCreate)
	observe(18, 4)
	observe(19, 5)
	s.setApps(row("mixed", 17), 21)
	s.setApps(nil, 24)
	require.Equal(t, [5]uint64{1, 0, 0, 0, 0}, s.series[scopeKey{class: application, id: "A", name: "A"}].counts)
	require.Equal(t, [5]uint64{0, 0, 0, 0, 1}, s.series[scopeKey{class: application, id: "B", name: "B"}].counts)
	require.Nil(t, s.series[scopeKey{class: application, id: "mixed", name: "mixed"}])
}

func TestReleaseLossWhileAnOlderExitIsStillQueued(t *testing.T) {
	r := &batchReader{}
	s := &scopedRuntime{reader: r, counts: newScopedCounts(), warn: t.Logf}
	s.counts.setCgroups([]cgroupRow{{Cgroup: 19, ID: "worker"}})
	group := s.counts.cgroups[19]
	r.batch = native.Batch{Loss: 1, ReleaseLoss: 1, Produced: 200, Consumed: 80, More: true}
	_, err := s.drain()
	require.NoError(t, err)
	r.batch = native.Batch{Loss: 1, ReleaseLoss: 1, Produced: 240, Consumed: 160, More: true, Events: []native.Event{{Kind: native.TaskExit, CgroupID: 19, ExitID: native.ExitIdentity{Sequence: 5}}}}
	_, err = s.drain()
	require.NoError(t, err)
	r.batch = native.Batch{Loss: 1, ReleaseLoss: 1, Produced: 240, Consumed: 240}
	_, err = s.drain()
	require.NoError(t, err)
	require.EqualValues(t, 1, group.counts[2])
	require.Zero(t, group.outstanding)
	require.Empty(t, s.counts.exits)
	r.batch = native.Batch{Loss: 1, ReleaseLoss: 1, Produced: 300, Consumed: 300, Events: []native.Event{{Kind: native.TaskExit, CgroupID: 19, ExitID: native.ExitIdentity{Sequence: 6}}}}
	_, err = s.drain()
	require.NoError(t, err)
	require.Equal(t, 1, group.outstanding)
}

func TestUnresolvedDirectoryRetainsItsStartUntilNamed(t *testing.T) {
	s := newScopedCounts()
	s.receive(native.Event{Kind: native.ProcessStart, CgroupID: 81})
	for i := 0; i < 9; i++ {
		s.setCgroups([]cgroupRow{{Cgroup: 81, Pending: true}})
		require.Empty(t, s.series)
	}
	s.setCgroups([]cgroupRow{{Cgroup: 81, ID: "cgroup_pod"}})
	require.EqualValues(t, 1, s.cgroups[81].counts[0])
}

func TestExitWithoutPairCountsWithoutRetainingGroup(t *testing.T) {
	s := newScopedCounts()
	s.setCgroups([]cgroupRow{{Cgroup: 12, ID: "worker"}})
	group := s.cgroups[12]
	s.receive(native.Event{Kind: native.TaskExit, CgroupID: 12})
	require.EqualValues(t, 1, group.counts[2])
	require.Zero(t, group.outstanding)
	require.Empty(t, s.exits)
}

func TestAppScanObservationLimit(t *testing.T) {
	r := &batchReader{}
	s := &scopedRuntime{reader: r, counts: newScopedCounts(), warn: t.Logf}
	reader := native.ProcReader{PIDNamespace: 1, TID: 2}
	s.counts.setReader(reader)
	// Each PID supplies two stat reads in a complete classification.
	for i := 0; i < maxScopeEntries; i += 256 {
		r.batch.Events = r.batch.Events[:0]
		for j := 0; j < 256; j++ {
			r.batch.Events = append(r.batch.Events, native.Event{
				Kind: native.ProcWitness, SubjectPID: uint32((i+j)/2 + 1), Reader: reader,
			})
		}
		_, err := s.drain()
		require.NoError(t, err)
	}
	require.False(t, s.appGap)
	require.Len(t, s.counts.witness, maxScopeEntries/2)
	r.batch.Events = []native.Event{{Kind: native.ProcessStart, CgroupID: 11}}
	_, err := s.drain()
	require.NoError(t, err)
	require.True(t, s.appGap)
	require.Empty(t, s.counts.witness)
	require.EqualValues(t, 1, s.counts.cgroups[11].counts[0])
}
