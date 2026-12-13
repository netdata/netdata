// SPDX-License-Identifier: GPL-3.0-or-later

package dcstat

import (
	"context"
	"errors"
	"slices"
	"testing"

	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dcstat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/taskidentity"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testMapReader struct {
	*ebpftest.Reader[native.Snapshot]
	counts  map[uint32]native.LookupCounters
	scanErr error
}

func (r *testMapReader) ReadPIDs(context.Context) ([]native.PIDSnapshot, error) {
	var samples []native.PIDSnapshot
	for pid, counts := range r.counts {
		samples = append(samples, native.PIDSnapshot{PID: pid, Counters: counts})
	}
	return samples, r.scanErr
}

func (r *testMapReader) ReadPID(pid uint32) (native.LookupCounters, error) { return r.counts[pid], nil }
func (r *testMapReader) DeletePID(pid uint32) error {
	delete(r.counts, pid)
	return nil
}

func TestPIDMapBaselines(t *testing.T) {
	const pid = 73
	reader := &testMapReader{counts: map[uint32]native.LookupCounters{pid: {Reference: 12}}}
	task := taskidentity.Stat{Start: 1, Comm: "first", Present: true}
	var afterTraversal func()
	var rows []pidshm.DCStatRow
	var publishErr error
	output := &testPIDOutput{publish: func(sample []pidshm.DCStatRow) error {
		rows = slices.Clone(sample)
		return publishErr
	}}
	tracker := newPIDMapTracker(reader, output, pidtracker.Sources{
		Task: func(uint32) taskidentity.Stat {
			if afterTraversal != nil {
				afterTraversal()
			}
			return task
		},
		PublicationTime: func() (uint64, error) { return 100, nil },
	})
	collect := func() error { return tracker.Collect(t.Context()) }
	first := pidshm.DCStatRow{PID: pid, Start: 1, Comm: "first", CT: 100}
	require.NoError(t, collect())
	require.Equal(t, []pidshm.DCStatRow{first}, rows)
	reader.counts[pid] = native.LookupCounters{Reference: 14, Slow: 1, Miss: 1}
	require.NoError(t, collect())
	first.Current = pidshm.DCStatCounters{Reference: 2, Slow: 1, Miss: 1}
	require.Equal(t, []pidshm.DCStatRow{first}, rows)
	require.NoError(t, collect())
	require.Empty(t, rows)

	afterTraversal = func() {
		// The first task makes nine more references before exiting.
		reader.counts[pid] = native.LookupCounters{Reference: 23, Slow: 1, Miss: 1}
		task = taskidentity.Stat{Start: 2, Comm: "next", Present: true}
		afterTraversal = nil
	}
	require.NoError(t, collect())
	next := pidshm.DCStatRow{PID: pid, Start: 2, Comm: "next", CT: 100}
	require.Equal(t, []pidshm.DCStatRow{next}, rows)
	reader.counts[pid] = native.LookupCounters{Reference: 24, Slow: 2, Miss: 1}
	require.NoError(t, collect())
	next.Current = pidshm.DCStatCounters{Reference: 1, Slow: 1}
	require.Equal(t, []pidshm.DCStatRow{next}, rows)

	publishErr = errors.New("shared memory write failed")
	reader.counts[pid] = native.LookupCounters{Reference: 25, Slow: 2, Miss: 1}
	require.ErrorIs(t, collect(), publishErr)
	publishErr = nil
	task.Err = errors.New("task temporarily unreadable")
	require.ErrorIs(t, collect(), task.Err)
	require.Empty(t, rows)
	task.Err = nil
	reader.counts[pid] = native.LookupCounters{Reference: 26, Slow: 3, Miss: 2}
	require.NoError(t, collect())
	next.Previous = next.Current
	next.Current = pidshm.DCStatCounters{Reference: 3, Slow: 2, Miss: 1}
	require.Equal(t, []pidshm.DCStatRow{next}, rows)

	task.Gone = true
	require.NoError(t, collect())
	require.Empty(t, rows)
	require.Empty(t, reader.counts)
	task.Gone = false // A reuse within the same procfs tick still starts fresh after a confirmed exit.
	reader.counts[pid] = native.LookupCounters{Reference: 1}
	require.NoError(t, collect())
	require.Equal(t, []pidshm.DCStatRow{{PID: pid, Start: 2, Comm: "next", CT: 100}}, rows)
}

func TestManagedDCStatMapScanFailureKeepsHostAndWithdrawsPIDData(t *testing.T) {
	reader := &testMapReader{
		Reader: ebpftest.NewReader[native.Snapshot](t.Context()),
		counts: map[uint32]native.LookupCounters{8: {Reference: 5}, 3: {Reference: 4}},
	}
	var rows []pidshm.DCStatRow
	closed := false
	output := &testPIDOutput{publish: func(sample []pidshm.DCStatRow) error {
		rows = slices.Clone(sample)
		return nil
	}, close: func() { closed = true }}
	c := New(pidpublish.New())
	c.CollectPIDs = true
	c.open = func(pids bool) (native.Reader, error) {
		assert.True(t, pids)
		return reader, nil
	}
	c.startPIDs = func(int) (pidOutput, error) { return output, nil }
	c.pidSources = pidtracker.Sources{
		Task:            func(pid uint32) taskidentity.Stat { return taskidentity.Stat{Start: uint64(pid), Present: true} },
		PublicationTime: func() (uint64, error) { return 100, nil },
	}
	job := ebpftest.NewJob[native.Snapshot](t, "dcstat", c, c.UpdateEvery)
	job.Start()
	ebpftest.Receive(t, job.Run.StartupDone())
	require.NoError(t, job.Run.StartupErr())
	wire := job.Collect(reader.Reader, readResult{Snapshot: native.Snapshot{LookupCounters: native.LookupCounters{Reference: 20, Slow: 4, Miss: 2}}})
	ratioID, referenceID := assertChartDefinitions(t, wire)
	assert.NotContains(t, wire, "dcstat_pid_ring_drops", "the cumulative PID map has no ring")
	require.Equal(t, []pidshm.DCStatRow{{PID: 3, Start: 3, CT: 100}, {PID: 8, Start: 8, CT: 100}}, rows)
	rows = nil
	reader.scanErr = errors.New("incomplete map scan")
	reader.counts[3] = native.LookupCounters{Reference: 7}
	wire = job.Collect(reader.Reader, readResult{Snapshot: native.Snapshot{LookupCounters: native.LookupCounters{Reference: 25, Slow: 4, Miss: 2}}})
	assertChartSamples(t, wire, ratioID, referenceID, 92, 5, 0, 0)
	require.Nil(t, rows)
	require.EqualValues(t, 1, output.invalidated.Load())

	reader.scanErr = nil
	job.Collect(reader.Reader, readResult{Snapshot: native.Snapshot{LookupCounters: native.LookupCounters{Reference: 25, Slow: 4, Miss: 2}}})
	require.Equal(t, []pidshm.DCStatRow{{PID: 3, Start: 3, CT: 100, Current: pidshm.DCStatCounters{Reference: 3}}}, rows)
	job.Cleanup()
	require.True(t, closed)
	require.EqualValues(t, 1, reader.CloseCount())
}
