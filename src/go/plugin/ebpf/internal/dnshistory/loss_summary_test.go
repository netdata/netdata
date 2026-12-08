// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
)

func TestStoreSummarizesBothEvictedLossListsAcrossRestart(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	start := time.Now().Truncate(DefaultMaxDuration).Add(time.Hour).UnixMicro()
	c.usec.Store(start)
	const step = int64(time.Second / time.Microsecond)
	const checkpoints = maxIntervals + 3
	store := storeWithJournal(dir, c, checkpoints)
	stop := startStore(t, store)
	require.True(t, store.Coverage(t.Context(), 0, 0).StreamAbsent)

	first := store.Begin(defaultPolicy())
	for n := 1; n <= checkpoints; n++ {
		first.checkpointAt(c.step(time.Second), dns.Stats{SocketDrops: uint64(n)})
	}
	end := c.now().UnixMicro()
	// Let the recorder drain and persist the last checkpoint before stepping back.
	require.Eventually(t, func() bool {
		result := store.Coverage(t.Context(), end-1, end)
		return result.Reason == ReasonKnownLoss && len(result.OlderLossSummaries) == 0
	}, 30*time.Second, 50*time.Millisecond)
	first.End()
	c.usec.Store(start + step)
	second := store.Begin(defaultPolicy())
	for n := 1; n < checkpoints; n++ {
		second.checkpointAt(c.step(time.Second), dns.Stats{PendingSkips: uint64(n)})
	}
	second.End()

	check := func(store *Store) {
		t.Helper()
		want := []LossSummary{{AfterUsec: start, BeforeUsec: start + 3*step, Losses: Losses{SocketDrops: 3, PendingSkips: 2}}}
		var older Coverage
		require.Eventually(t, func() bool {
			older = store.Coverage(t.Context(), start+step, start+step+1)
			return len(older.OlderLossSummaries) != 0 && older.OlderLossSummaries[0].Losses.PendingSkips == 2
		}, 30*time.Second, 50*time.Millisecond)
		require.Equal(t, StateUnknown, older.State)
		require.Equal(t, want, older.OlderLossSummaries)
		require.Empty(t, older.OverlappingLosses)
		for _, i := range older.Intervals {
			require.Zero(t, i.Losses)
		}

		recent := store.Coverage(t.Context(), start+3*step, end)
		require.Empty(t, recent.OlderLossSummaries)
		require.Len(t, recent.Intervals, maxIntervals)
		require.Len(t, recent.OverlappingLosses, maxIntervals)
		for n := range maxIntervals {
			require.Equal(t, Losses{SocketDrops: 1}, recent.Intervals[n].Losses)
			require.Equal(t, Losses{PendingSkips: 1}, recent.OverlappingLosses[n].Losses)
		}
	}
	check(store)
	stop()

	restarted := storeWithJournal(dir, c, checkpoints)
	startStore(t, restarted)
	check(restarted)

	// A partially aged source range still owns its full counters.
	age := DefaultMaxDuration.Microseconds()
	c.usec.Store(start + age + 2*step)
	run := restarted.Begin(defaultPolicy())
	at := c.step(time.Microsecond)
	run.checkpointAt(at, dns.Stats{})
	require.Equal(t, StateVerified, restarted.Coverage(t.Context(), at-1, at).State)
	// The off interval and new checkpoint evict two more exact counters.
	older := restarted.Coverage(t.Context(), start+2*step, start+3*step).OlderLossSummaries
	require.Equal(t, []LossSummary{{AfterUsec: start, BeforeUsec: start + 5*step, Losses: Losses{SocketDrops: 5, PendingSkips: 2}}}, older)

	c.usec.Store(start + age + 5*step)
	run.checkpointAt(c.now().UnixMicro(), dns.Stats{})
	require.Empty(t, restarted.Coverage(t.Context(), start+2*step, start+3*step).OlderLossSummaries)
}

func TestOlderLossSummariesExpireWithOngoingEvictions(t *testing.T) {
	policy := defaultPolicy()
	s := ledger{Policy: policy}
	width := policy.MaxDuration.Microseconds() / lossBucketsPerRetention
	start := time.Now().Truncate(DefaultMaxDuration).UnixMicro()
	for epoch := 0; epoch < 4*lossBucketsPerRetention; epoch++ {
		bucketStart := start + int64(epoch)*width
		// Use the regular interval path so each period both overflows the
		// exact history and folds in loss from previous periods.
		last := bucketStart
		for n := 1; n <= maxIntervals+1; n++ {
			before := bucketStart + int64(n)
			s.add(Interval{AfterUsec: last, BeforeUsec: before, State: StatePartial, Reason: ReasonKnownLoss, Losses: Losses{SocketDrops: 1}})
			last = before
		}
		cut := last - policy.MaxDuration.Microseconds()
		s.prune(cut)
		require.LessOrEqual(t, len(s.OlderLosses), lossBucketsPerRetention)
		for _, summary := range s.OlderLosses {
			require.Greater(t, summary.BeforeUsec, cut)
			require.LessOrEqual(t, summary.BeforeUsec-summary.AfterUsec, width)
		}
		if epoch >= lossBucketsPerRetention {
			require.GreaterOrEqual(t, s.OlderLosses[0].AfterUsec, start+width)
		}
	}
}

func TestOlderLossSummariesBoundExceptionalClockSpans(t *testing.T) {
	policy := defaultPolicy()
	s := ledger{Policy: policy}
	const count = 2 * maxOlderLossSummaries
	start := time.Now().Truncate(DefaultMaxDuration).UnixMicro()
	width := policy.MaxDuration.Microseconds()
	for n := range count {
		before := start + int64(n+1)*width
		s.summarizeLoss(Interval{AfterUsec: before - 1, BeforeUsec: before, Losses: Losses{QueueRejected: 2}})
	}
	require.Len(t, s.OlderLosses, maxOlderLossSummaries)
	var total uint64
	for _, bucket := range s.OlderLosses {
		total += bucket.Losses.QueueRejected
	}
	require.EqualValues(t, 2*count, total)
	require.Equal(t, start+width-1, s.OlderLosses[0].AfterUsec)
	require.Equal(t, start+count*width, s.OlderLosses[len(s.OlderLosses)-1].BeforeUsec)
}

func TestLossCountersSurviveByteEvictionUntilTheyAgeOut(t *testing.T) {
	state := ledger{Version: stateVersion, Policy: defaultPolicy()}
	state.add(Interval{AfterUsec: 100, BeforeUsec: 110, State: StatePartial, Reason: ReasonKnownLoss, Losses: Losses{SocketDrops: 2}})
	state.add(Interval{AfterUsec: 110, BeforeUsec: 120, State: StatePartial, Reason: ReasonKnownLoss, Losses: Losses{QueueRejected: 3}})
	state.add(Interval{AfterUsec: 103, BeforeUsec: 105, State: StatePartial, Reason: ReasonKnownLoss, Losses: Losses{PendingSkips: 1}})
	state.ExpiredBefore = 115
	state.prune(90)

	dir := t.TempDir()
	require.NoError(t, state.save(dir))
	state, err := readLedger(dir)
	require.NoError(t, err)
	query := func(after, before int64) (Coverage, Losses) {
		t.Helper()
		result := Coverage{Retained: &Retained{Rows: 1, FirstObservedUsec: 115}}
		state.projectCoverage(&result, coverageQuery{after: after, before: before, proof: 120}, 0, 0, false)
		var total Losses
		for _, i := range result.Intervals {
			total.add(i.Losses)
		}
		for _, i := range result.OverlappingLosses {
			total.add(i.Losses)
		}
		for _, bucket := range result.OlderLossSummaries {
			total.add(bucket.Losses)
		}
		return result, total
	}
	expired, total := query(103, 105)
	require.Equal(t, StateExpired, expired.State)
	require.Equal(t, Losses{SocketDrops: 2, PendingSkips: 1}, total)
	expired, total = query(110, 115)
	require.Equal(t, StateExpired, expired.State)
	require.Equal(t, Losses{QueueRejected: 3}, total)
	_, total = query(100, 120)
	require.Equal(t, Losses{SocketDrops: 2, QueueRejected: 3, PendingSkips: 1}, total)
	state.prune(120)
	_, total = query(100, 120)
	require.Zero(t, total)
}
