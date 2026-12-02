// SPDX-License-Identifier: GPL-3.0-or-later

package dcstat

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dcstat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/taskidentity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPIDTrackerPublishesEventActions(t *testing.T) {
	f := newPIDFixture()
	f.tasks[23] = taskidentity.Stat{Start: 2, Comm: "test-b", Present: true}
	f.tasks[17] = taskidentity.Stat{Start: 1, Comm: "test-a", Present: true}
	f.consume(23, 8, native.PIDSlow)
	f.consume(17, 9, native.PIDReference)
	require.Zero(t, f.taskReads, "event ingestion must not read procfs")

	// First observation publishes a zero delta for each process, sorted by PID.
	require.NoError(t, f.collect(t.Context(), 10))
	assert.Equal(t, []pidshm.DCStatRow{
		{PID: 17, Start: 1, Comm: "test-a", CT: 10},
		{PID: 23, Start: 2, Comm: "test-b", CT: 10},
	}, f.rows)

	f.consume(17, 10, native.PIDSlowMiss) // buffered at the baseline cutoff
	f.consume(17, 11, native.PIDReference)
	f.consume(17, 12, native.PIDReference)
	f.consume(17, 13, native.PIDSlow)
	f.consume(17, 14, native.PIDSlowMiss)
	require.NoError(t, f.collect(t.Context(), 20))
	assert.Equal(t, []pidshm.DCStatRow{{
		PID: 17, Start: 1, Comm: "test-a", CT: 20,
		Current: pidshm.DCStatCounters{Reference: 2, Slow: 2, Miss: 1},
	}}, f.rows)

	require.NoError(t, f.collect(t.Context(), 30))
	assert.Empty(t, f.rows, "idle rows do not refresh their clock")

	f.consume(17, 31, native.PIDReference)
	require.NoError(t, f.collect(t.Context(), 40))
	assert.Equal(t, []pidshm.DCStatRow{{
		PID: 17, Start: 1, Comm: "test-a", CT: 40,
		Current:  pidshm.DCStatCounters{Reference: 3, Slow: 2, Miss: 1},
		Previous: pidshm.DCStatCounters{Reference: 2, Slow: 2, Miss: 1},
	}}, f.rows)
}

func TestPIDTrackerKeepsEventsAfterBaselineStamp(t *testing.T) {
	f := newPIDFixture()
	f.tasks[17] = taskidentity.Stat{Start: 1, Comm: "test-a", Present: true}
	f.consume(17, 9, native.PIDSlowMiss)
	drained := make(chan struct{})
	f.tracker.now = func() (uint64, error) {
		const stamp = 10
		consume := func() {
			f.consume(17, stamp+1, native.PIDReference)
			close(drained)
		}
		// If ingestion can run before the clock returns, force that order.
		// Otherwise let the event wait on the same lock as a ring drain.
		if f.tracker.mu.TryLock() {
			f.tracker.mu.Unlock()
			consume()
		} else {
			go consume()
		}
		return stamp, nil
	}
	require.NoError(t, f.tracker.collect(t.Context()))
	<-drained
	assert.Equal(t, []pidshm.DCStatRow{{PID: 17, Start: 1, Comm: "test-a", CT: 10}}, f.rows)

	require.NoError(t, f.collect(t.Context(), 20))
	assert.Equal(t, []pidshm.DCStatRow{{
		PID: 17, Start: 1, Comm: "test-a", CT: 20,
		Current: pidshm.DCStatCounters{Reference: 1},
	}}, f.rows)
}

func TestPIDTrackerRetriesPublicationAndKeepsEventsDuringWrite(t *testing.T) {
	f := newPIDFixture()
	f.tasks[17] = taskidentity.Stat{Start: 1, Comm: "test-a", Present: true}
	f.consume(17, 9, native.PIDReference)
	require.NoError(t, f.collect(t.Context(), 10))
	f.consume(17, 11, native.PIDReference)
	require.NoError(t, f.collect(t.Context(), 20))

	f.consume(17, 21, native.PIDReference)
	f.consume(17, 22, native.PIDSlowMiss)
	writeErr := errors.New("publication rejected")
	f.publish = func(_ []pidshm.DCStatRow) error {
		f.consume(17, 31, native.PIDReference)
		return writeErr
	}
	require.ErrorIs(t, f.collect(t.Context(), 30), writeErr)

	f.publish = nil
	require.NoError(t, f.collect(t.Context(), 40))
	assert.Equal(t, []pidshm.DCStatRow{{
		PID: 17, Start: 1, Comm: "test-a", CT: 40,
		Current:  pidshm.DCStatCounters{Reference: 3, Slow: 1, Miss: 1},
		Previous: pidshm.DCStatCounters{Reference: 1},
	}}, f.rows)
	require.NoError(t, f.collect(t.Context(), 50))
	assert.Empty(t, f.rows, "success commits all pending counters exactly once")
}

func TestPIDTrackerDiscardsObservedOldProcess(t *testing.T) {
	for name, observed := range map[string]taskidentity.Stat{
		"exit":  {Gone: true},
		"reuse": {Start: 2, Comm: "new", Present: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPIDFixture()
			f.tasks[17] = taskidentity.Stat{Start: 1, Comm: "old", Present: true}
			f.consume(17, 9, native.PIDReference)
			require.NoError(t, f.collect(t.Context(), 10))
			f.consume(17, 11, native.PIDReference)
			f.publish = func([]pidshm.DCStatRow) error { return errors.New("publication rejected") }
			require.Error(t, f.collect(t.Context(), 15))
			f.publish = nil

			f.tasks[17] = observed
			require.NoError(t, f.collect(t.Context(), 20))
			if observed.Gone {
				assert.Empty(t, f.rows)
				// A buffered old event may create an unverified entry again.
				f.consume(17, 19, native.PIDSlowMiss)
				f.tasks[17] = taskidentity.Stat{Start: 2, Comm: "new", Present: true}
				require.NoError(t, f.collect(t.Context(), 30))
				assert.Equal(t, []pidshm.DCStatRow{{PID: 17, Start: 2, Comm: "new", CT: 30}}, f.rows)
			} else {
				assert.Equal(t, []pidshm.DCStatRow{{PID: 17, Start: 2, Comm: "new", CT: 20}}, f.rows)
			}

			f.consume(17, 19, native.PIDSlowMiss) // delivered after new identity was verified
			f.consume(17, 31, native.PIDReference)
			require.NoError(t, f.collect(t.Context(), 40))
			assert.Equal(t, []pidshm.DCStatRow{{
				PID: 17, Start: 2, Comm: "new", CT: 40, Current: pidshm.DCStatCounters{Reference: 1},
			}}, f.rows)
		})
	}
}

func TestPIDTrackerWithholdsUnverifiedIdentity(t *testing.T) {
	f := newPIDFixture()
	task := taskidentity.Stat{Start: 1, Comm: "test-a", Present: true}
	f.tasks[17] = task
	f.consume(17, 9, native.PIDReference)
	require.NoError(t, f.collect(t.Context(), 10))

	taskErr := errors.New("verification temporarily unavailable")
	f.tasks[17] = taskidentity.Stat{Err: taskErr}
	f.consume(17, 11, native.PIDReference)
	require.ErrorIs(t, f.collect(t.Context(), 20), taskErr)
	assert.Empty(t, f.rows)

	f.tasks[17] = task
	f.consume(17, 21, native.PIDSlowMiss)
	require.NoError(t, f.collect(t.Context(), 30))
	assert.Equal(t, []pidshm.DCStatRow{{
		PID: 17, Start: 1, Comm: "test-a", CT: 30,
		Current: pidshm.DCStatCounters{Reference: 1, Slow: 1, Miss: 1},
	}}, f.rows)
}

func TestPIDTrackerClockFailureWithdrawsRowsAndRetiresObservedExit(t *testing.T) {
	f := newPIDFixture()
	f.tasks[17] = taskidentity.Stat{Start: 1, Comm: "live", Present: true}
	f.tasks[23] = taskidentity.Stat{Start: 2, Comm: "old", Present: true}
	f.consume(17, 8, native.PIDReference)
	f.consume(23, 9, native.PIDReference)
	require.NoError(t, f.collect(t.Context(), 10))

	f.consume(17, 11, native.PIDReference)
	f.consume(23, 12, native.PIDReference)
	f.tasks[23] = taskidentity.Stat{Gone: true}
	clockErr := errors.New("monotonic clock unavailable")
	f.tracker.now = func() (uint64, error) { return 0, clockErr }
	require.ErrorIs(t, f.tracker.collect(t.Context()), clockErr)
	assert.EqualValues(t, 1, f.tracker.output.(*testPIDOutput).invalidated.Load())

	// A PID reused within one procfs tick can share the previous start value.
	// An observed exit still retires its previous counters.
	f.tasks[23] = taskidentity.Stat{Start: 2, Comm: "new", Present: true}
	f.consume(23, 21, native.PIDSlowMiss)
	require.NoError(t, f.collect(t.Context(), 30))
	assert.Equal(t, []pidshm.DCStatRow{
		{PID: 17, Start: 1, Comm: "live", CT: 30, Current: pidshm.DCStatCounters{Reference: 1}},
		{PID: 23, Start: 2, Comm: "new", CT: 30},
	}, f.rows)
}

func TestPIDTrackerKeepsTheV6RowCap(t *testing.T) {
	f := newPIDFixture()
	for pid := uint32(1); pid <= pidshm.MaxRows+1; pid++ {
		f.tasks[pid] = taskidentity.Stat{Start: uint64(pid), Present: true}
		f.consume(pid, 9, native.PIDReference)
	}
	require.NoError(t, f.collect(t.Context(), 10))
	require.Len(t, f.rows, pidshm.MaxRows)
	assert.EqualValues(t, pidshm.MaxRows, f.rows[len(f.rows)-1].PID)
	assert.Equal(t, pidshm.MaxRows, f.taskReads)

	f.tasks[1] = taskidentity.Stat{Gone: true}
	require.NoError(t, f.collect(t.Context(), 20))
	f.consume(pidshm.MaxRows+1, 21, native.PIDReference)
	require.NoError(t, f.collect(t.Context(), 30))
	assert.Equal(t, []pidshm.DCStatRow{{PID: pidshm.MaxRows + 1, Start: pidshm.MaxRows + 1, CT: 30}}, f.rows)
}

type testPIDOutput struct {
	publish     func([]pidshm.DCStatRow) error
	close       func()
	invalidated atomic.Int32
}

func (o *testPIDOutput) Publish(rows []pidshm.DCStatRow) error { return o.publish(rows) }
func (o *testPIDOutput) Invalidate()                           { o.invalidated.Add(1) }
func (o *testPIDOutput) Close() {
	if o.close != nil {
		o.close()
	}
}

type pidFixture struct {
	tracker   *pidTracker
	tasks     map[uint32]taskidentity.Stat
	taskReads int
	rows      []pidshm.DCStatRow
	publish   func([]pidshm.DCStatRow) error
}

func newPIDFixture() *pidFixture {
	f := &pidFixture{tasks: make(map[uint32]taskidentity.Stat)}
	f.tracker = newPIDTracker(&testPIDOutput{
		publish: func(rows []pidshm.DCStatRow) error {
			if f.publish != nil {
				return f.publish(rows)
			}
			f.rows = slices.Clone(rows)
			return nil
		},
	})
	f.tracker.task = func(pid, _ uint32) taskidentity.Stat {
		f.taskReads++
		return f.tasks[pid]
	}
	return f
}

func (f *pidFixture) consume(pid uint32, time uint64, action native.PIDAction) {
	f.tracker.consume([]native.PIDEvent{{TGID: pid, Time: time, Action: action}})
}

func (f *pidFixture) collect(ctx context.Context, stamp uint64) error {
	f.tracker.now = func() (uint64, error) { return stamp, nil }
	return f.tracker.collect(ctx)
}
