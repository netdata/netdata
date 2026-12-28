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
			begin := c.afterWarmup()
			previous := c.step(20 * time.Second)
			run.checkpointAt(previous, dns.Stats{})
			require.Equal(t, StateVerified, store.Coverage(t.Context(), begin, previous).State)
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
				result := store.Coverage(t.Context(), deadline, deadline+1)
				require.Equal(t, StateUnknown, result.State)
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
	require.NotEqual(t, StateVerified, result.State)

	end := c.step(10 * time.Second)
	run.checkpointAt(end, stats)
	deadline := statsAt + dns.QueryTimeoutUsec
	result = store.Coverage(t.Context(), deadline, deadline+1)
	require.NotEqual(t, StateVerified, result.State)
	require.Equal(t, StateVerified, store.Coverage(t.Context(), deadline+1, end).State)
}

func TestStoreSocketStatsRollbackRevokesEarlierProof(t *testing.T) {
	c := newClock()
	store := storeWithJournal(testDir(t), c, 4)
	startStore(t, store)
	run := store.Begin(defaultPolicy())
	start := c.afterWarmup()
	previous := c.step(20 * time.Second)
	run.checkpointAt(previous, dns.Stats{})
	require.Equal(t, StateVerified, store.Coverage(t.Context(), start, previous).State)

	wall := c.step(time.Second)
	// The clock rolls back during the statistics read. The capture side
	// supplies an earlier proof cutoff while keeping the checkpoint wall.
	floor := c.step(-11 * time.Second)
	run.Checkpoint(dns.HistoryCheckpoint{
		AtUsec: wall, VerifiedThroughUsec: floor, SocketStatsThroughUsec: wall,
		Stats: dns.Stats{SocketDrops: 1},
	})
	deadline := floor + dns.QueryTimeoutUsec
	affected := store.Coverage(t.Context(), deadline, deadline+1)
	require.Equal(t, StateUnknown, affected.State)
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

func TestStoreFullQueueIncludesRejectedPendingDeadlineInLossWindow(t *testing.T) {
	c := newClock()
	store := storeWithJournal(testDir(t), c, 1)
	pause := pauseFirstCaptureWrite(store)
	defer pause.resume()
	startStore(t, store)
	run := store.Begin(defaultPolicy())
	start := c.afterWarmup()
	deadline := c.step(time.Second)
	wall := c.step(3 * time.Second)
	run.Checkpoint(dns.HistoryCheckpoint{AtUsec: wall, VerifiedThroughUsec: deadline})
	require.Equal(t, StateVerified, store.Coverage(t.Context(), start, deadline).State)

	run.Record(transaction(wall, "in-flight.example"))
	pause.wait(t)
	run.Record(transaction(wall, "queued.example"))
	for _, at := range []int64{deadline, deadline + 1} {
		timeout := transaction(at, "dropped-timeout.example")
		timeout.StartUsec, timeout.TimedOut = at-dns.QueryTimeoutUsec, true
		run.Record(timeout)
	}
	run.checkpointAt(c.step(time.Second), dns.Stats{}) // also rejected
	pause.resume()
	drained := store.Coverage(t.Context(), wall, wall+1)
	require.NotNil(t, drained.Retained)
	require.EqualValues(t, 2, drained.Retained.Rows)

	recovery := c.step(time.Second)
	run.checkpointAt(recovery, dns.Stats{})
	loss := store.Coverage(t.Context(), deadline, deadline+1)
	require.Equal(t, StatePartial, loss.State)
	require.Equal(t, ReasonKnownLoss, loss.Reason)
	require.Equal(t, StateUnknown, store.Coverage(t.Context(), start, deadline).State)
	end := c.step(time.Second)
	run.checkpointAt(end, dns.Stats{})
	require.Equal(t, StateVerified, store.Coverage(t.Context(), recovery, end).State)
}

func TestRejectedDeadlineBeforeClockOverlap(t *testing.T) {
	c := newClock()
	s := storeWithJournal(testDir(t), c, 1)
	pause := pauseFirstCaptureWrite(s)
	defer pause.resume()
	startStore(t, s)
	run := s.Begin(defaultPolicy())
	start := c.afterWarmup()
	deadline := c.step(time.Second)
	high := c.step(3 * time.Second)
	run.Checkpoint(dns.HistoryCheckpoint{AtUsec: high, VerifiedThroughUsec: deadline})
	require.Equal(t, StateVerified, s.Coverage(t.Context(), start, deadline).State)

	run.Record(transaction(high, "writing.example"))
	pause.wait(t)
	run.Record(transaction(high, "queued.example"))
	timeout := transaction(deadline, "rejected.example")
	timeout.StartUsec, timeout.TimedOut = deadline-dns.QueryTimeoutUsec, true
	run.Record(timeout)
	pause.resume()
	require.NotNil(t, s.Coverage(t.Context(), start, deadline).Retained)

	repeated := c.step(-time.Second)
	run.checkpointAt(repeated, dns.Stats{})
	loss := s.Coverage(t.Context(), deadline, deadline+1)
	require.Equal(t, StatePartial, loss.State)
	require.Equal(t, ReasonKnownLoss, loss.Reason)
	require.Equal(t, ReasonClockOverlap, s.Coverage(t.Context(), repeated, high).Reason)
	require.Equal(t, ReasonNoCheckpoint, s.Coverage(t.Context(), start, deadline).Reason)
}

func TestStoreFullQueueRevokesEarlierProof(t *testing.T) {
	for _, test := range []struct {
		name    string
		dropped bool
		retire  bool
	}{
		{name: "rejected rollback checkpoint"},
		{name: "rejected timeout", dropped: true},
		{name: "rejected timeout before retirement", dropped: true, retire: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newClock()
			store := storeWithJournal(testDir(t), c, 1)
			pause := pauseFirstCaptureWrite(store)
			defer pause.resume()
			startStore(t, store)
			run := store.Begin(defaultPolicy())
			start := c.afterWarmup()
			previous := c.step(20 * time.Second)
			run.checkpointAt(previous, dns.Stats{})
			require.Equal(t, StateVerified, store.Coverage(t.Context(), start, previous).State)

			run.Record(transaction(previous, "in-flight.example"))
			pause.wait(t)
			run.Record(transaction(previous, "queued.example"))
			affected := previous - 5*time.Second.Microseconds()
			if test.dropped {
				timeout := transaction(affected, "rejected-timeout.example")
				timeout.StartUsec = affected - dns.QueryTimeoutUsec
				timeout.TimedOut = true
				run.Record(timeout)
			} else {
				run.checkpointAt(c.step(-5*time.Second), dns.Stats{})
				c.step(6 * time.Second)
			}
			if test.retire {
				run.End()
			}
			pause.resume()

			result := store.Coverage(t.Context(), affected, affected+1)
			require.Equal(t, StateUnknown, result.State)
			require.NotNil(t, result.Retained)
			require.EqualValues(t, 2, result.Retained.Rows)
			if !test.retire {
				recovered := c.step(15 * time.Second)
				run.checkpointAt(recovered, dns.Stats{})
				require.NotEqual(t, StateVerified, store.Coverage(t.Context(), affected, affected+1).State)
				end := c.step(time.Second)
				run.checkpointAt(end, dns.Stats{})
				require.Equal(t, StateVerified, store.Coverage(t.Context(), recovered, end).State)
				require.Equal(t, StateUnknown, store.Coverage(t.Context(), affected, affected+1).State)
			}
		})
	}
}
