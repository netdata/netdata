// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

func TestStorePreservesShortRunsWhileWorkerIsBlocked(t *testing.T) {
	for _, next := range []bool{false, true} {
		t.Run(fmt.Sprintf("successor-%t", next), func(t *testing.T) {
			testStoreShortRuns(t, next)
		})
	}
}

func testStoreShortRuns(t *testing.T, next bool) {
	t.Helper()
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 1)
	entered, unblock := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-unblock:
		default:
			close(unblock)
		}
	}()
	openReal := s.open
	var attempt atomic.Int64
	s.open = func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
		if attempt.Add(1) == 1 {
			close(entered)
			<-unblock
		}
		return openReal(ctx, policy)
	}
	stop := startStore(t, s)
	first := s.Begin(defaultPolicy())
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("recorder never entered the blocked open")
	}
	first.Record(transaction(c.step(time.Second), "queued.example"))
	c.step(time.Second)
	first.End()

	begin := c.step(time.Second)
	short := s.Begin(defaultPolicy())
	for i := range 3 {
		short.Record(transaction(c.step(time.Microsecond), fmt.Sprintf("rejected-%d.example", i)))
	}
	c.step(time.Second)
	short.End()

	c.step(time.Second)
	short = s.Begin(defaultPolicy())
	short.Record(transaction(c.step(time.Microsecond), "second-rejected.example"))
	lossAt := c.step(time.Microsecond)
	short.checkpointAt(lossAt, dns.Stats{PendingSkips: 2})
	end := c.step(time.Second)
	short.End()

	now := c.step(time.Second)
	var successor *Run
	if next {
		successor = s.Begin(defaultPolicy())
		defer successor.End()
	}
	close(unblock)

	check := func(store *Store) {
		t.Helper()
		result := store.Coverage(t.Context(), begin, end)
		require.Equal(t, StatePartial, result.State)
		require.Len(t, result.Intervals, 1)
		assert.Equal(t, Losses{QueueRejected: 4, PendingSkips: 2}, result.Intervals[0].Losses)
		assert.Equal(t, StateDisabled, store.Coverage(t.Context(), end, now).State)
	}
	check(s)
	if next {
		verifyCarryoverHorizon(t, s, successor, c, now, lossAt)
	}
	stop()

	c.step(time.Second)
	restarted := storeWithJournal(dir, c, 1)
	startStore(t, restarted)
	check(restarted)
}

func TestStoreCaptureLossAffectsPendingTerminalHorizon(t *testing.T) {
	for _, stats := range []dns.Stats{{PendingSkips: 1}, {SocketDrops: 1}, {ReassemblyDiscards: 1}} {
		t.Run(fmt.Sprintf("stats-%d-%d-%d", stats.PendingSkips, stats.SocketDrops, stats.ReassemblyDiscards), func(t *testing.T) {
			dir := testDir(t)
			c := newClock()
			s := storeWithJournal(dir, c, 8)
			startStore(t, s)
			start := c.now().UnixMicro()
			run := s.Begin(defaultPolicy())
			checkpoint := c.step(time.Second)
			run.checkpointAt(checkpoint, stats)
			first := s.Coverage(t.Context(), start, checkpoint)
			require.Equal(t, StatePartial, first.State)
			require.Len(t, first.Intervals, 1)
			assert.Equal(t, Losses{PendingSkips: stats.PendingSkips, SocketDrops: stats.SocketDrops, ReassemblyDiscards: stats.ReassemblyDiscards}, first.Intervals[0].Losses)

			end := c.step(10 * time.Second)
			run.checkpointAt(end, stats)
			affected := s.Coverage(t.Context(), checkpoint, checkpoint+dns.QueryTimeoutUsec+1)
			require.Equal(t, StatePartial, affected.State)
			require.Len(t, affected.Intervals, 1)
			assert.Equal(t, Losses{}, affected.Intervals[0].Losses)
			assert.Equal(t, StateVerified, s.Coverage(t.Context(), checkpoint+dns.QueryTimeoutUsec+1, end).State)
		})
	}
}

func TestStoreCaptureLossHorizonSurvivesReplacementAndRestart(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart-%t", restart), func(t *testing.T) {
			dir := testDir(t)
			c := newClock()
			s := storeWithJournal(dir, c, 8)
			stop := startStore(t, s)
			begin := c.now().UnixMicro()
			first := s.Begin(defaultPolicy())
			lossAt := c.step(time.Second)
			first.checkpointAt(lossAt, dns.Stats{SocketDrops: 2})
			before := s.Coverage(t.Context(), begin, lossAt)
			require.Equal(t, StatePartial, before.State)
			require.Len(t, before.Intervals, 1)
			assert.Equal(t, Losses{SocketDrops: 2}, before.Intervals[0].Losses)

			c.step(time.Second)
			first.End()
			if restart {
				stop()
				c.step(time.Second)
				s = storeWithJournal(dir, c, 8)
				startStore(t, s)
			}
			replacedAt := c.now().UnixMicro()
			next := s.Begin(defaultPolicy())
			verifyCarryoverHorizon(t, s, next, c, replacedAt, lossAt)
		})
	}
}

func TestStoreCaptureLossHorizonUsesFinalRejectedCheckpoint(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 1)
	entered, unblock := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-unblock:
		default:
			close(unblock)
		}
	}()
	openReal := s.open
	s.open = func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
		close(entered)
		<-unblock
		return openReal(ctx, policy)
	}
	startStore(t, s)
	begin := c.now().UnixMicro()
	first := s.Begin(defaultPolicy())
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("recorder never entered the blocked open")
	}
	at := c.step(time.Second)
	first.Record(transaction(at, "queued.example"))
	lossAt := c.step(time.Second)
	statsThrough := c.step(2 * time.Second)
	stats := dns.Stats{ReassemblyDiscards: 3, SocketDrops: 2}
	first.Checkpoint(dns.HistoryCheckpoint{
		AtUsec: lossAt, VerifiedThroughUsec: lossAt, SocketStatsThroughUsec: statsThrough, Stats: stats,
	})
	// Neither checkpoint fits the queue. The final cumulative sample is
	// earlier than the first statistics read after the wall clock rolls back.
	retiredAt := c.step(-time.Second)
	first.Checkpoint(dns.HistoryCheckpoint{
		AtUsec: retiredAt, VerifiedThroughUsec: retiredAt, SocketStatsThroughUsec: retiredAt, Stats: stats,
	})
	first.End()
	replacedAt := c.step(time.Second)
	next := s.Begin(defaultPolicy())
	close(unblock)
	before := s.Coverage(t.Context(), begin, retiredAt)
	require.Equal(t, StatePartial, before.State)
	require.Len(t, before.Intervals, 1)
	assert.Equal(t, Losses{ReassemblyDiscards: 3, SocketDrops: 2}, before.Intervals[0].Losses)
	verifyCarryoverHorizon(t, s, next, c, replacedAt, statsThrough)
}

func verifyCarryoverHorizon(t *testing.T, s *Store, run *Run, c *clock, began, lossAt int64) {
	t.Helper()
	horizon := lossAt + dns.QueryTimeoutUsec + 1
	require.Less(t, began, horizon)
	end := c.step(10 * time.Second)
	run.checkpointAt(end, dns.Stats{})
	partial := s.Coverage(t.Context(), began, horizon)
	require.Equal(t, StatePartial, partial.State)
	require.Len(t, partial.Intervals, 1)
	assert.Equal(t, ReasonCaptureLossTail, partial.Intervals[0].Reason)
	assert.Equal(t, Losses{}, partial.Intervals[0].Losses)
	assert.Equal(t, StateVerified, s.Coverage(t.Context(), horizon, end).State)
}

func TestStoreClockRollbackWithUnclaimedRunDowngradesPriorCoverage(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 1)
	entered, unblock := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-unblock:
		default:
			close(unblock)
		}
	}()
	openReal := s.open
	var attempt atomic.Int64
	s.open = func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
		if attempt.Add(1) == 2 {
			close(entered)
			<-unblock
		}
		return openReal(ctx, policy)
	}
	stop := startStore(t, s)
	begin := c.now().UnixMicro()
	first := s.Begin(defaultPolicy())
	verifiedUntil := c.step(10 * time.Second)
	first.checkpointAt(verifiedUntil, dns.Stats{})
	require.Equal(t, StateVerified, s.Coverage(t.Context(), begin, verifiedUntil).State)
	first.End()

	c.step(time.Second)
	policy := defaultPolicy()
	policy.RotationDuration += time.Second
	second := s.Begin(policy)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("recorder never entered the blocked open")
	}
	second.Record(transaction(c.step(time.Second), "queued.example"))
	second.End()

	lossStart := c.step(-8 * time.Second)
	require.Greater(t, lossStart, begin)
	skipped := s.Begin(policy)
	skipped.Record(transaction(c.step(time.Second), "rejected-rollback.example"))
	lossEnd := c.step(time.Second)
	require.Less(t, lossEnd, verifiedUntil)
	skipped.End()
	c.step(20 * time.Second)
	close(unblock)

	check := func(store *Store) {
		t.Helper()
		result := store.Coverage(t.Context(), lossStart+50, lossEnd-50)
		require.Equal(t, StateUnknown, result.State)
		assert.Equal(t, ReasonClockOverlap, result.Reason)
		require.Len(t, result.OverlappingLosses, 1)
		assert.Equal(t, lossStart, result.OverlappingLosses[0].AfterUsec)
		assert.Equal(t, lossEnd, result.OverlappingLosses[0].BeforeUsec)
		assert.Equal(t, Losses{QueueRejected: 1}, result.OverlappingLosses[0].Losses)
		for _, interval := range result.Intervals {
			assert.Zero(t, interval.Losses.QueueRejected)
		}
		for _, window := range [][2]int64{{begin, lossStart}, {lossEnd, verifiedUntil}} {
			otherwise := store.Coverage(t.Context(), window[0], window[1])
			assert.Equal(t, StateVerified, otherwise.State)
			assert.Empty(t, otherwise.OverlappingLosses)
		}
	}
	check(s)
	stop()

	restarted := storeWithJournal(dir, c, 1)
	startStore(t, restarted)
	check(restarted)
}
