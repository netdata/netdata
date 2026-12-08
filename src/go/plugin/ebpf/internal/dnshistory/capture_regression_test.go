// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

func TestStorePendingWallDeadlineRevokesEarlierProof(t *testing.T) {
	for _, test := range []struct {
		name      string
		queueFull bool
		retire    bool
		skipped   bool
	}{
		{name: "accepted"},
		{name: "queue full", queueFull: true},
		{name: "retired with full queue", queueFull: true, retire: true},
		{name: "unclaimed run", queueFull: true, retire: true, skipped: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := testDir(t)
			c := newClock()
			store := storeWithJournal(dir, c, 1)
			pause := pauseFirstCaptureWrite(store)
			defer pause.resume()
			stop := startStore(t, store)
			run := store.Begin(defaultPolicy())
			previous := c.step(20 * time.Second)
			run.checkpointAt(previous, dns.Stats{})
			require.Equal(t, StateVerified, store.Coverage(t.Context(), run.start, previous).State)
			if test.queueFull {
				run.Record(transaction(previous, "in-flight.example"))
				pause.wait(t)
				run.Record(transaction(previous, "queued.example"))
			}
			if test.skipped {
				run.End()
				c.step(time.Second)
				run = store.Begin(defaultPolicy())
			}

			// A clock correction takes place between collection cycles. The question
			// starts at the repeated wall time and stays pending after the clock recovers.
			start := c.step(-10 * time.Second)
			deadline := start + dns.QueryTimeoutUsec
			wall := c.step(11 * time.Second)
			run.Checkpoint(dns.HistoryCheckpoint{AtUsec: wall, VerifiedThroughUsec: deadline})
			if test.retire {
				run.End()
			}
			pause.resume()

			check := func(store *Store) {
				t.Helper()
				require.Equal(t, StateVerified, store.Coverage(t.Context(), deadline-1, deadline).State)
				result := store.Coverage(t.Context(), deadline, deadline+1)
				require.Equal(t, StateUnknown, result.State)
				require.Equal(t, ReasonClockOverlap, result.Reason)
			}
			check(store)
			stop()

			c.step(time.Second)
			restarted := storeWithJournal(dir, c, 1)
			startStore(t, restarted)
			check(restarted)
		})
	}
}

func TestStoreDelayedSocketStatsExtendTerminalHorizon(t *testing.T) {
	c := newClock()
	store := storeWithJournal(testDir(t), c, 4)
	startStore(t, store)
	run := store.Begin(defaultPolicy())
	wall := c.step(time.Second)
	statsAt := c.step(2 * time.Second)
	stats := dns.Stats{SocketDrops: 1}
	run.Checkpoint(dns.HistoryCheckpoint{
		AtUsec: wall, VerifiedThroughUsec: wall, SocketStatsThroughUsec: statsAt, Stats: stats,
	})
	result := store.Coverage(t.Context(), run.start, wall)
	require.Equal(t, StatePartial, result.State)
	require.Len(t, result.Intervals, 1)
	require.EqualValues(t, 1, result.Intervals[0].Losses.SocketDrops)

	end := c.step(10 * time.Second)
	run.checkpointAt(end, stats)
	deadline := statsAt + dns.QueryTimeoutUsec
	result = store.Coverage(t.Context(), deadline, deadline+1)
	require.Equal(t, StatePartial, result.State)
	require.Equal(t, ReasonCaptureLossTail, result.Reason)
	require.Equal(t, StateVerified, store.Coverage(t.Context(), deadline+1, end).State)
}

func TestStoreSocketStatsRollbackRevokesEarlierProof(t *testing.T) {
	c := newClock()
	store := storeWithJournal(testDir(t), c, 4)
	startStore(t, store)
	run := store.Begin(defaultPolicy())
	previous := c.step(20 * time.Second)
	run.checkpointAt(previous, dns.Stats{})
	require.Equal(t, StateVerified, store.Coverage(t.Context(), run.start, previous).State)

	wall := c.step(time.Second)
	// The clock rolls back during the statistics read. The capture side
	// supplies an earlier proof cutoff while keeping the checkpoint wall.
	floor := c.step(-11 * time.Second)
	run.Checkpoint(dns.HistoryCheckpoint{
		AtUsec: wall, VerifiedThroughUsec: floor, SocketStatsThroughUsec: wall,
		Stats: dns.Stats{SocketDrops: 1},
	})
	require.Equal(t, StateVerified, store.Coverage(t.Context(), floor-1, floor).State)
	deadline := floor + dns.QueryTimeoutUsec
	affected := store.Coverage(t.Context(), deadline, deadline+1)
	require.Equal(t, StateUnknown, affected.State)
	require.Equal(t, ReasonClockOverlap, affected.Reason)
}

type pausingCaptureWriter struct {
	streamWriter
	beforeFirstWrite func()
}

func (w *pausingCaptureWriter) Write(e dns.Event) error {
	if w.beforeFirstWrite != nil {
		w.beforeFirstWrite()
		w.beforeFirstWrite = nil
	}
	return w.streamWriter.Write(e)
}

type captureWritePause struct {
	entered, unblock chan struct{}
}

func (p captureWritePause) wait(t *testing.T) {
	t.Helper()
	select {
	case <-p.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("recorder never entered the blocked write")
	}
}

func (p captureWritePause) resume() {
	select {
	case <-p.unblock:
	default:
		close(p.unblock)
	}
}

func pauseFirstCaptureWrite(store *Store) captureWritePause {
	pause := captureWritePause{entered: make(chan struct{}), unblock: make(chan struct{})}
	open := store.open
	store.open = func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
		writer, err := open(ctx, policy)
		if err != nil {
			return nil, err
		}
		return &pausingCaptureWriter{streamWriter: writer, beforeFirstWrite: func() {
			close(pause.entered)
			<-pause.unblock
		}}, nil
	}
	return pause
}

func TestStoreEqualRetirementPreservesQueueRejections(t *testing.T) {
	t.Run("direct retirement", func(t *testing.T) {
		testStoreEqualRetirementPreservesQueueRejections(t, false)
	})
	t.Run("checkpoint at the same time", func(t *testing.T) {
		testStoreEqualRetirementPreservesQueueRejections(t, true)
	})
}

func testStoreEqualRetirementPreservesQueueRejections(t *testing.T, checkpoint bool) {
	t.Helper()
	dir := testDir(t)
	c := newClock()
	store := storeWithJournal(dir, c, 1)
	pause := pauseFirstCaptureWrite(store)
	defer pause.resume()
	stop := startStore(t, store)

	run := store.Begin(defaultPolicy())
	end := c.step(20 * time.Second)
	run.checkpointAt(end, dns.Stats{})
	require.Equal(t, StateVerified, store.Coverage(t.Context(), run.start, end).State)
	run.Record(transaction(end, "in-flight.example"))
	pause.wait(t)
	run.Record(transaction(end, "queued.example"))
	rejectedAt := c.step(-8 * time.Second)
	run.Record(transaction(rejectedAt, "rejected.example"))
	require.Equal(t, end, c.step(8*time.Second))
	if checkpoint {
		pause.resume()
		store.Coverage(t.Context(), 0, 0) // Drain the queued row.
		run.checkpointAt(end, dns.Stats{})
		require.Equal(t, StateUnknown, store.Coverage(t.Context(), rejectedAt, end).State)
	}
	run.End()
	pause.resume()

	check := func(store *Store) {
		t.Helper()
		require.Equal(t, StateVerified, store.Coverage(t.Context(), run.start, rejectedAt).State)
		result := store.Coverage(t.Context(), rejectedAt, end)
		require.Equal(t, StateUnknown, result.State)
		require.Equal(t, ReasonClockOverlap, result.Reason)
		require.Equal(t, []Interval{
			{AfterUsec: rejectedAt, BeforeUsec: end, State: StatePartial, Reason: ReasonKnownLoss,
				Losses: Losses{QueueRejected: 1}},
		}, result.OverlappingLosses)
	}
	check(store)
	stop()

	c.step(time.Second)
	restarted := storeWithJournal(dir, c, 1)
	startStore(t, restarted)
	check(restarted)
}

func TestStoreFullQueuePreservesEarlierProofInvalidation(t *testing.T) {
	for _, test := range []struct {
		name     string
		pending  bool
		drop     bool
		accepted bool
		retire   bool
	}{
		{name: "superseded pending checkpoint", pending: true, drop: true},
		{name: "rejected timeout without checkpoint", drop: true},
		{name: "rejected rollback checkpoint"},
		{name: "rejected rollback followed by acceptance", accepted: true},
		{name: "rejected rollback followed by retirement", retire: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := testDir(t)
			c := newClock()
			store := storeWithJournal(dir, c, 1)
			pause := pauseFirstCaptureWrite(store)
			defer pause.resume()
			stop := startStore(t, store)
			run := store.Begin(defaultPolicy())
			previous := c.step(20 * time.Second)
			run.checkpointAt(previous, dns.Stats{})
			require.Equal(t, StateVerified, store.Coverage(t.Context(), run.start, previous).State)
			run.Record(transaction(previous, "in-flight.example"))
			pause.wait(t)
			run.Record(transaction(previous, "queued.example"))

			affected := previous - 5*time.Second.Microseconds()
			switch {
			case test.pending:
				wall := c.step(time.Second)
				run.Checkpoint(dns.HistoryCheckpoint{AtUsec: wall, VerifiedThroughUsec: affected})
			case !test.drop:
				run.checkpointAt(c.step(-5*time.Second), dns.Stats{})
				c.step(6 * time.Second)
			}
			if test.drop {
				timeout := transaction(affected, "rejected-timeout.example")
				timeout.StartUsec = affected - dns.QueryTimeoutUsec
				timeout.TimedOut = true
				run.Record(timeout)
			}
			wall := c.step(time.Second)
			if test.pending {
				// This snapshot has no pending deadline and still cannot enter the queue.
				run.checkpointAt(wall, dns.Stats{})
			}
			if test.retire {
				run.End()
			}
			pause.resume()
			if test.accepted {
				// The next accepted checkpoint covers later wall time. It must
				// carry invalidation even before Coverage runs reconciliation.
				require.Eventually(t, func() bool { return len(store.queue) == 0 }, time.Second, time.Millisecond)
				wall = c.step(time.Second)
				run.checkpointAt(wall, dns.Stats{})
			}

			check := func(store *Store) {
				t.Helper()
				require.Equal(t, StateVerified, store.Coverage(t.Context(), affected-1, affected).State)
				result := store.Coverage(t.Context(), affected, affected+1)
				require.Equal(t, StateUnknown, result.State)
				require.Equal(t, ReasonClockOverlap, result.Reason)
			}
			check(store)
			if test.drop {
				wall = c.step(time.Second)
				run.checkpointAt(wall, dns.Stats{})
				run.End()
				losses := store.Coverage(t.Context(), run.start, wall)
				var rejected uint64
				for _, intervals := range [][]Interval{losses.Intervals, losses.OverlappingLosses} {
					for _, interval := range intervals {
						rejected += interval.Losses.QueueRejected
					}
				}
				require.EqualValues(t, 1, rejected)
			}
			stop()

			c.step(time.Second)
			restarted := storeWithJournal(dir, c, 1)
			startStore(t, restarted)
			check(restarted)
		})
	}
}
