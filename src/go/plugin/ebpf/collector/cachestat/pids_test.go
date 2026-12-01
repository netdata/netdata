// SPDX-License-Identifier: GPL-3.0-or-later

package cachestat

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/cachestat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/taskidentity"
)

func (p *pidTracker) collectRows(ctx context.Context, samples []native.PIDSnapshot, stamp uint64, discard func(uint32) error) ([]pidshm.CachestatRow, error) {
	var rows []pidshm.CachestatRow
	err := p.collect(ctx, samples, stamp, discard, func(snapshot []pidshm.CachestatRow) error {
		rows = snapshot
		return nil
	})
	return rows, err
}

func TestPIDRowsUseFreshDeltasAcrossStableMapEntries(t *testing.T) {
	p := newPIDTracker()
	p.task = func(tgid, tid uint32) taskidentity.Stat { return taskidentity.Stat{Present: true, Start: uint64(tid)} }
	neverDelete := func(uint32) error { t.Fatal("deleted live task"); return nil }
	samples := []native.PIDSnapshot{
		{TID: 8, TGID: 8, Created: 1, Comm: "leader", Counters: native.Snapshot{MarkPageAccessed: 100}},
		{TID: 9, TGID: 8, Created: 2, Comm: "worker", Counters: native.Snapshot{MarkPageAccessed: 200}},
	}
	rows, err := p.collectRows(t.Context(), samples, 1000, neverDelete)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Zero(t, rows[0].Hit)

	samples[0].Counters.MarkPageAccessed += 5
	samples[1].Counters.MarkPageAccessed += 10
	samples[1].Counters.AddToPageCacheLru += 3
	samples[1].Counters.MarkBufferDirty++
	rows, err = p.collectRows(t.Context(), samples, 2000, neverDelete)
	require.NoError(t, err)
	require.EqualValues(t, 8, rows[0].PID)
	require.Equal(t, "leader", rows[0].Comm)
	require.EqualValues(t, 2000, rows[0].CT)
	require.EqualValues(t, 8, rows[0].Start)
	require.EqualValues(t, 11, rows[0].Hit)
	require.EqualValues(t, 3, rows[0].Miss)
	require.EqualValues(t, 1, rows[0].Dirty)
	require.EqualValues(t, 78, rows[0].Ratio)
	require.EqualValues(t, 15, rows[0].Current.MarkPageAccessed)

	// A member exits. Its recorded activity remains in the group's totals.
	samples[0].Counters.MarkPageAccessed += 2
	rows, err = p.collectRows(t.Context(), samples[:1], 3000, neverDelete)
	require.NoError(t, err)
	require.EqualValues(t, 2, rows[0].Hit)
	require.EqualValues(t, 15, rows[0].Previous.MarkPageAccessed)
	require.EqualValues(t, 17, rows[0].Current.MarkPageAccessed)
	require.EqualValues(t, 3000, rows[0].CT)
}

func TestPIDRowsHandleKernelCounterWrap(t *testing.T) {
	p := newPIDTracker()
	p.task = func(uint32, uint32) taskidentity.Stat { return taskidentity.Stat{Present: true, Start: 17} }
	neverDelete := func(uint32) error { t.Fatal("deleted live task"); return nil }
	samples := []native.PIDSnapshot{{TID: 8, TGID: 8, Created: 1}}
	// Two CPU slots each contain events. The first wraps while the second
	// stays at 100. The aggregate decreases even though five events occurred.
	samples[0].Counters.MarkPageAccessed = math.MaxUint32 - 2 + 100
	_, err := p.collectRows(t.Context(), samples, 1000, neverDelete)
	require.NoError(t, err)
	samples[0].Counters.MarkPageAccessed = 2 + 100
	rows, err := p.collectRows(t.Context(), samples, 2000, neverDelete)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.EqualValues(t, 5, rows[0].Hit)
}

func TestPIDRowsDropReusedTIDAndRetryFailedRemoval(t *testing.T) {
	p := newPIDTracker()
	start := uint64(40)
	p.task = func(tgid, tid uint32) taskidentity.Stat { return taskidentity.Stat{Present: true, Start: start} }
	samples := []native.PIDSnapshot{{
		TID: 30, TGID: 30, Created: 2, Counters: native.Snapshot{MarkPageAccessed: 1000},
	}}
	var deletes int
	remove := func(tid uint32) error {
		require.EqualValues(t, 30, tid)
		deletes++
		if deletes == 1 {
			return errors.New("delete failed")
		}
		return nil
	}
	_, err := p.collectRows(t.Context(), samples, 1000, remove)
	require.NoError(t, err)
	start++ // PID reused before the collector observed an empty task directory.
	samples[0].Counters.MarkPageAccessed += 700
	rows, err := p.collectRows(t.Context(), samples, 2000, remove)
	require.ErrorContains(t, err, "delete failed")
	require.Equal(t, []pidshm.CachestatRow{{PID: 30, Start: start}}, rows)
	rows, err = p.collectRows(t.Context(), samples, 3000, remove)
	require.NoError(t, err)
	require.Equal(t, []pidshm.CachestatRow{{PID: 30, Start: start}}, rows)
	require.Equal(t, 2, deletes)

	samples[0].Created++
	samples[0].Counters.MarkPageAccessed = 4
	rows, err = p.collectRows(t.Context(), samples, 4000, remove)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Zero(t, rows[0].Hit)
	require.Zero(t, rows[0].Previous.MarkPageAccessed)
}

func TestPIDRowsExcludeUnverifiableTasks(t *testing.T) {
	p := newPIDTracker()
	p.task = func(tgid, tid uint32) taskidentity.Stat {
		switch tid {
		case 3:
			return taskidentity.Stat{Gone: true}
		case 5:
			return taskidentity.Stat{Err: errors.New("procfs access denied")}
		default:
			return taskidentity.Stat{Present: true, Start: 17}
		}
	}
	var removed []uint32
	rows, err := p.collectRows(t.Context(), []native.PIDSnapshot{
		{TID: 3, TGID: 3}, {TID: 5, TGID: 5}, {TID: 8, TGID: 8}, {TID: 7, TGID: 7},
	}, 1000, func(tid uint32) error { removed = append(removed, tid); return nil })
	require.ErrorContains(t, err, "procfs access denied")
	require.Equal(t, []uint32{3}, removed)
	require.Len(t, rows, 2)
	require.EqualValues(t, 7, rows[0].PID)
	require.EqualValues(t, 8, rows[1].PID)
	require.Equal(t, rows[0].CT, rows[1].CT)
}

func TestPIDRowsRetryUnpublishedActivityForLiveProcess(t *testing.T) {
	p := newPIDTracker()
	start := uint64(17)
	p.task = func(uint32, uint32) taskidentity.Stat { return taskidentity.Stat{Present: true, Start: start} }
	discard := func(uint32) error { return nil }
	samples := []native.PIDSnapshot{{TID: 8, TGID: 8, Created: 1}, {TID: 9, TGID: 8, Created: 2}}
	busy := errors.New("publication timed out")
	fail := func([]pidshm.CachestatRow) error { return busy }
	var published pidshm.CachestatRow
	accept := func(rows []pidshm.CachestatRow) error {
		require.Len(t, rows, 1)
		published = rows[0]
		return nil
	}
	require.NoError(t, p.collect(t.Context(), samples, 10, discard, accept))
	samples[1].Counters.MarkPageAccessed += 5
	require.ErrorIs(t, p.collect(t.Context(), samples, 20, discard, fail), busy)
	// The worker exits between scans. Its pending activity belongs to the
	// same live process even though its thread baseline is no longer present.
	samples = samples[:1]
	samples[0].Counters.MarkPageAccessed += 2
	require.ErrorIs(t, p.collect(t.Context(), samples, 30, discard, fail), busy)
	require.NoError(t, p.collect(t.Context(), samples, 40, discard, accept))
	require.EqualValues(t, 7, published.Hit)
	require.EqualValues(t, 0, published.Previous.MarkPageAccessed)
	require.EqualValues(t, 7, published.Current.MarkPageAccessed)
	require.NoError(t, p.collect(t.Context(), samples, 50, discard, accept))
	require.Zero(t, published.Hit)

	samples[0].Counters.MarkPageAccessed += 3
	require.ErrorIs(t, p.collect(t.Context(), samples, 60, discard, fail), busy)
	start++
	samples[0].Created++
	require.NoError(t, p.collect(t.Context(), samples, 70, discard, accept))
	require.EqualValues(t, start, published.Start)
	require.EqualValues(t, 70, published.CT)
	require.Zero(t, published.Hit)
	require.Zero(t, published.Current.MarkPageAccessed)
}

func TestPIDRowsRetryAfterTheOnlyWorkerExits(t *testing.T) {
	p := newPIDTracker()
	p.maxGroups = 1
	exited := false
	p.task = func(tgid, tid uint32) taskidentity.Stat {
		if tid != tgid && exited {
			return taskidentity.Stat{Gone: true}
		}
		return taskidentity.Stat{Start: uint64(tid), Present: true}
	}
	var discarded []uint32
	discard := func(tid uint32) error { discarded = append(discarded, tid); return nil }
	samples := []native.PIDSnapshot{{TID: 9, TGID: 8, Comm: "worker", Created: 1}}
	_, err := p.collectRows(t.Context(), samples, 10, discard)
	require.NoError(t, err)
	busy := errors.New("publication timed out")
	fail := func([]pidshm.CachestatRow) error { return busy }
	samples[0].Counters.MarkPageAccessed += 5
	require.ErrorIs(t, p.collect(t.Context(), samples, 20, discard, fail), busy)
	exited = true
	require.ErrorIs(t, p.collect(t.Context(), samples, 30, discard, fail), busy)
	require.Equal(t, []uint32{9}, discarded)
	// The only slot is reserved for the pending process. A fresh key can be
	// observed once the pending delta has been delivered.
	newProcess := []native.PIDSnapshot{{TID: 16, TGID: 16, Created: 2}}
	rows, err := p.collectRows(t.Context(), newProcess, 40, discard)
	require.ErrorContains(t, err, "capacity of 1 processes reached")
	require.Len(t, rows, 1)
	require.EqualValues(t, 8, rows[0].PID)
	require.EqualValues(t, 5, rows[0].Hit)
	rows, err = p.collectRows(t.Context(), newProcess, 50, discard)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.EqualValues(t, 16, rows[0].PID)
	require.Zero(t, rows[0].Hit)
}

func TestPIDRowsResumeAfterTemporaryProcfsError(t *testing.T) {
	p := newPIDTracker()
	denied := errors.New("procfs access denied")
	var inaccessible bool
	p.task = func(uint32, uint32) taskidentity.Stat {
		if inaccessible {
			return taskidentity.Stat{Err: denied}
		}
		return taskidentity.Stat{Start: 71, Present: true}
	}
	samples := []native.PIDSnapshot{{TID: 8, TGID: 8, Created: 1}}
	discard := func(uint32) error { t.Fatal("deleted an unverified task"); return nil }
	var rows []pidshm.CachestatRow
	accept := func(snapshot []pidshm.CachestatRow) error { rows = snapshot; return nil }
	require.NoError(t, p.collect(t.Context(), samples, 10, discard, accept))
	samples[0].Counters.MarkPageAccessed += 5
	require.NoError(t, p.collect(t.Context(), samples, 20, discard, accept))
	inaccessible = true
	samples[0].Counters.MarkPageAccessed += 6
	require.ErrorIs(t, p.collect(t.Context(), samples, 30, discard, accept), denied)
	require.Empty(t, rows)
	inaccessible = false
	samples[0].Counters.MarkPageAccessed += 2
	require.NoError(t, p.collect(t.Context(), samples, 40, discard, accept))
	require.Len(t, rows, 1)
	require.EqualValues(t, 8, rows[0].Hit)
	require.EqualValues(t, 5, rows[0].Previous.MarkPageAccessed)
	require.EqualValues(t, 13, rows[0].Current.MarkPageAccessed)
}

func TestPIDRowsWitnessNewLeaderWhenDisposingAStaleWorker(t *testing.T) {
	for _, reused := range []bool{false, true} {
		name := "same leader"
		if reused {
			name = "new leader"
		}
		t.Run(name, func(t *testing.T) {
			p := newPIDTracker()
			p.maxGroups = 1
			leaderStart, workerStart := uint64(40), uint64(41)
			p.task = func(tgid, tid uint32) taskidentity.Stat {
				switch tid {
				case 8:
					return taskidentity.Stat{Present: true, Start: leaderStart}
				case 9:
					return taskidentity.Stat{Present: true, Start: workerStart}
				default:
					return taskidentity.Stat{Present: true, Start: 20}
				}
			}
			old := native.PIDSnapshot{TID: 9, TGID: 8, Created: 1}
			var removed []uint32
			discard := func(tid uint32) error { removed = append(removed, tid); return nil }
			_, err := p.collectRows(t.Context(), []native.PIDSnapshot{old}, 100, discard)
			require.NoError(t, err)

			if reused {
				leaderStart = 50
			}
			workerStart = 51
			unrelated := native.PIDSnapshot{TID: 12, TGID: 12, Created: 2}
			rows, err := p.collectRows(t.Context(), []native.PIDSnapshot{old, unrelated}, 200, discard)
			require.NoError(t, err)
			require.Equal(t, []uint32{9}, removed)
			if reused {
				require.Len(t, rows, 2)
				require.Equal(t, pidshm.CachestatRow{PID: 8, Start: leaderStart}, rows[0])
				rows = rows[1:]
			}
			require.Len(t, rows, 1)
			require.EqualValues(t, 12, rows[0].PID)
			require.EqualValues(t, 200, rows[0].CT)
			require.Len(t, p.groups, 1)
		})
	}
}

func TestPIDRowsWitnessReplacementOfAPendingProcess(t *testing.T) {
	p := newPIDTracker()
	start := uint64(40)
	p.task = func(uint32, uint32) taskidentity.Stat { return taskidentity.Stat{Present: true, Start: start} }
	samples := []native.PIDSnapshot{{TID: 9, TGID: 8, Created: 1}}
	discard := func(uint32) error { return nil }
	_, err := p.collectRows(t.Context(), samples, 100, discard)
	require.NoError(t, err)
	samples[0].Counters.MarkPageAccessed += 5
	busy := errors.New("publication busy")
	require.ErrorIs(t, p.collect(t.Context(), samples, 200, discard, func([]pidshm.CachestatRow) error { return busy }), busy)

	// The only worker's key left the map, but the pending scan can still
	// prove its group has since been replaced.
	start++
	rows, err := p.collectRows(t.Context(), nil, 300, discard)
	require.NoError(t, err)
	require.Equal(t, []pidshm.CachestatRow{{PID: 8, Start: start}}, rows)
	require.Empty(t, p.groups)
	require.Empty(t, p.threads)
}

func TestPIDRowsWitnessNewLeaderWhenTheWorkerCannotBeVerified(t *testing.T) {
	p := newPIDTracker()
	leaderStart := uint64(40)
	denied := errors.New("worker stat unavailable")
	p.task = func(tgid, tid uint32) taskidentity.Stat {
		if tid == tgid {
			return taskidentity.Stat{Present: true, Start: leaderStart}
		}
		if leaderStart > 40 {
			return taskidentity.Stat{Err: denied}
		}
		return taskidentity.Stat{Present: true, Start: 41}
	}
	samples := []native.PIDSnapshot{{TID: 9, TGID: 8, Created: 1}}
	discard := func(uint32) error { t.Fatal("deleted an unverified worker"); return nil }
	_, err := p.collectRows(t.Context(), samples, 100, discard)
	require.NoError(t, err)

	leaderStart = 50
	rows, err := p.collectRows(t.Context(), samples, 200, discard)
	require.ErrorIs(t, err, denied)
	require.Equal(t, []pidshm.CachestatRow{{PID: 8, Start: 50}}, rows)
}
