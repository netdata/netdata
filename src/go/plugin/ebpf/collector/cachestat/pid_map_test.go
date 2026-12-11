// SPDX-License-Identifier: GPL-3.0-or-later

package cachestat

import (
	"context"
	"errors"
	"slices"
	"testing"

	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/cachestat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidmap"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/taskidentity"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestManagedCachestatPIDMapPreservesV6Rows(t *testing.T) {
	const pid = 73
	const wireWrap = 1 << 32
	origin := native.Snapshot{
		MarkPageAccessed:   100,
		MarkBufferDirty:    20,
		AddToPageCacheLru:  80,
		AccountPageDirtied: 10,
	}
	reader := &testPIDMapReader{
		Reader: ebpftest.NewReader[native.Snapshot](t.Context()),
		counts: map[uint32]native.Snapshot{pid: origin},
	}
	task := taskidentity.Stat{Start: 1, Comm: "leader", Present: true}
	var beforeTaskRead func()
	var stamp uint64
	output := &testPIDOutput{}
	c := New(pidpublish.New())
	c.CollectPIDs = true
	c.open = func(pids bool) (native.Reader, error) {
		assert.True(t, pids)
		return reader, nil
	}
	c.startPIDs = func(int) (pidOutput, error) { return output, nil }
	c.pidSources = pidtracker.Sources{
		Task: func(n uint32) taskidentity.Stat {
			assert.EqualValues(t, pid, n)
			if beforeTaskRead != nil {
				beforeTaskRead()
			}
			return task
		},
		PublicationTime: func() (uint64, error) { return stamp, nil },
	}
	job := ebpftest.NewJob[native.Snapshot](t, "cachestat", c, c.UpdateEvery)
	job.Start()
	ebpftest.Receive(t, job.Run.StartupDone())
	require.NoError(t, job.Run.StartupErr())
	collect := func() string {
		stamp++
		return job.Collect(reader.Reader, readResult{Snapshot: native.Snapshot{MarkPageAccessed: stamp * 20}})
	}

	wire := collect()
	chartIDs := assertChartDefinitions(t, wire)
	first := pidshm.CachestatRow{PID: pid, Start: 1, Comm: "leader", CT: 1, Ratio: 100}
	require.Equal(t, []pidshm.CachestatRow{first}, output.rows)

	// Events from any worker of the live leader accrue to this TGID. A
	// failed publication leaves the v6 baseline in place for the retry.
	reader.counts[pid] = native.Snapshot{
		MarkPageAccessed:   origin.MarkPageAccessed + wireWrap + 15,
		MarkBufferDirty:    origin.MarkBufferDirty + 1,
		AddToPageCacheLru:  origin.AddToPageCacheLru + 4,
		AccountPageDirtied: origin.AccountPageDirtied + 1,
	}
	output.err = errors.New("shared memory write failed")
	wire = collect()
	assertChartSamples(t, wire, chartIDs, map[string]int{"ratio": 100, "dirty": 0, "hit": 40, "miss": 0})
	require.Equal(t, []pidshm.CachestatRow{first}, output.rows)

	reader.counts[pid] = native.Snapshot{
		MarkPageAccessed:   origin.MarkPageAccessed + wireWrap + 18,
		MarkBufferDirty:    origin.MarkBufferDirty + 2,
		AddToPageCacheLru:  origin.AddToPageCacheLru + 5,
		AccountPageDirtied: origin.AccountPageDirtied + 2,
	}
	output.err = nil
	collect()
	active := pidshm.CachestatRow{
		PID:   pid,
		Start: 1,
		Comm:  "leader",
		CT:    3,
		Ratio: 99,
		Dirty: 2,
		Hit:   wireWrap + 13,
		Miss:  3,
		Current: pidshm.Counters{
			MarkPageAccessed:   18,
			MarkBufferDirty:    2,
			AddToPageCacheLRU:  5,
			AccountPageDirtied: 2,
		},
	}
	require.Equal(t, []pidshm.CachestatRow{active}, output.rows)

	// The v6 consumers sum the cumulative fields across all live PIDs.
	// Keep them stable through idle intervals, with a fresh stamp and zero activity.
	idle := pidshm.CachestatRow{
		PID: pid, Start: 1, Comm: "leader", Ratio: 100, Current: active.Current, Previous: active.Current,
	}
	for range 2 {
		collect()
		idle.CT = stamp
		require.Equal(t, []pidshm.CachestatRow{idle}, output.rows)
	}

	// A replacement must anchor to the counters re-read after identity
	// verification, including any events that came in after traversal.
	beforeTaskRead = func() {
		counts := reader.counts[pid]
		counts.MarkPageAccessed += 12
		reader.counts[pid] = counts
		task = taskidentity.Stat{Start: 2, Comm: "replacement", Present: true}
		beforeTaskRead = nil
	}
	collect()
	replacement := pidshm.CachestatRow{PID: pid, Start: 2, Comm: "replacement", CT: 6, Ratio: 100}
	require.Equal(t, []pidshm.CachestatRow{replacement}, output.rows)

	counts := reader.counts[pid]
	counts.MarkPageAccessed += 5
	reader.counts[pid] = counts
	collect()
	replacement.CT, replacement.Hit = 7, 5
	replacement.Current.MarkPageAccessed = 5
	require.Equal(t, []pidshm.CachestatRow{replacement}, output.rows)

	task.Gone = true
	collect()
	require.Empty(t, output.rows)
	require.Empty(t, reader.counts)
	job.Cleanup()
	require.True(t, output.closed)
	require.EqualValues(t, 1, reader.CloseCount())
}

func TestPIDMapSkipsOnlyUnverifiedProcess(t *testing.T) {
	reader := &testPIDMapReader{counts: map[uint32]native.Snapshot{7: {}, 9: {}}}
	output := &testPIDOutput{}
	var identityErr error
	var stamp uint64
	tracker := pidtracker.NewMap(reader, output, pidtracker.Sources{
		Task: func(pid uint32) taskidentity.Stat {
			if pid == 7 && identityErr != nil {
				return taskidentity.Stat{Err: identityErr}
			}
			return taskidentity.Stat{Start: 1, Present: true}
		},
		PublicationTime: func() (uint64, error) {
			stamp++
			return stamp, nil
		},
	}, cachestatMapRow, pidtracker.AllMapRows)
	require.NoError(t, tracker.Collect(t.Context()))
	reader.counts[7] = native.Snapshot{MarkPageAccessed: 100}
	require.NoError(t, tracker.Collect(t.Context()))

	identityErr = errors.New("cannot verify process")
	reader.counts[7] = native.Snapshot{MarkPageAccessed: 110}
	reader.counts[9] = native.Snapshot{MarkPageAccessed: 5}
	require.ErrorIs(t, tracker.Collect(t.Context()), identityErr)
	require.Len(t, output.rows, 1)
	require.EqualValues(t, 9, output.rows[0].PID)
	require.EqualValues(t, 5, output.rows[0].Hit)

	identityErr = nil
	require.NoError(t, tracker.Collect(t.Context()))
	require.Len(t, output.rows, 2)
	require.EqualValues(t, 7, output.rows[0].PID)
	require.EqualValues(t, 10, output.rows[0].Hit)
	require.EqualValues(t, 100, output.rows[0].Previous.MarkPageAccessed)
	require.EqualValues(t, 110, output.rows[0].Current.MarkPageAccessed)
	require.Zero(t, output.rows[1].Hit)
}

type testPIDMapReader struct {
	*ebpftest.Reader[native.Snapshot]
	counts map[uint32]native.Snapshot
}

func (r *testPIDMapReader) ReadPIDs(context.Context) ([]pidmap.Sample[native.Snapshot], error) {
	var samples []pidmap.Sample[native.Snapshot]
	for pid, counts := range r.counts {
		samples = append(samples, pidmap.Sample[native.Snapshot]{PID: pid, Counters: counts})
	}
	return samples, nil
}

func (r *testPIDMapReader) ReadPID(pid uint32) (native.Snapshot, error) { return r.counts[pid], nil }

func (r *testPIDMapReader) DeletePID(pid uint32) error {
	delete(r.counts, pid)
	return nil
}

type testPIDOutput struct {
	rows   []pidshm.CachestatRow
	err    error
	closed bool
}

func (*testPIDOutput) BeginScan() func() { return func() {} }
func (o *testPIDOutput) Invalidate()     { o.rows = nil }
func (o *testPIDOutput) Close()          { o.closed = true }

func (o *testPIDOutput) Publish(rows []pidshm.CachestatRow) error {
	if o.err != nil {
		return o.err
	}
	o.rows = slices.Clone(rows)
	return nil
}
