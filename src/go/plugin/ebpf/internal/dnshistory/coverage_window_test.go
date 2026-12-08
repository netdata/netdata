// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
)

func TestStoreOffCoverageEndsAtCurrentTime(t *testing.T) {
	for _, previouslyRecording := range []bool{false, true} {
		name := "never started"
		if previouslyRecording {
			name = "after recording stopped"
		}
		t.Run(name, func(t *testing.T) {
			clock := newClock()
			store := storeWithJournal(testDir(t), clock, 4)
			startStore(t, store)
			// Start the worker before advancing the store clock.
			require.True(t, store.Coverage(t.Context(), 0, 0).StreamAbsent)
			if previouslyRecording {
				run := store.Begin(defaultPolicy())
				clock.step(time.Second)
				run.End()
			}
			now := clock.step(time.Second)
			for _, test := range []struct {
				name          string
				after, before int64
				state         string
				intervals     []Interval
			}{
				{"past", now - 10, now, StateDisabled, []Interval{
					{AfterUsec: now - 10, BeforeUsec: now, State: StateDisabled, Reason: ReasonDisabled},
				}},
				{"straddles now", now - 10, now + 10, StatePartial, []Interval{
					{AfterUsec: now - 10, BeforeUsec: now, State: StateDisabled, Reason: ReasonDisabled},
					{AfterUsec: now, BeforeUsec: now + 10, State: StateUnknown, Reason: ReasonNoCheckpoint},
				}},
				{"starts now", now, now + 10, StateUnknown, []Interval{
					{AfterUsec: now, BeforeUsec: now + 10, State: StateUnknown, Reason: ReasonNoCheckpoint},
				}},
				{"future", now + 10, now + 20, StateUnknown, []Interval{
					{AfterUsec: now + 10, BeforeUsec: now + 20, State: StateUnknown, Reason: ReasonNoCheckpoint},
				}},
			} {
				t.Run(test.name, func(t *testing.T) {
					result := store.Coverage(t.Context(), test.after, test.before)
					require.Equal(t, test.state, result.State)
					require.Equal(t, test.intervals, result.Intervals)
				})
			}
		})
	}
}

func TestStoreClockOverlapKeepsClaimedRunLossAcrossRestart(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	store := storeWithJournal(dir, c, 4)
	stop := startStore(t, store)
	first := store.Begin(defaultPolicy())
	verifiedThrough := c.step(10 * time.Second)
	first.checkpointAt(verifiedThrough, dns.Stats{})
	require.Equal(t, StateVerified, store.Coverage(t.Context(), first.start, verifiedThrough).State)
	first.End()
	// Reconcile the end before admitting the claimed run at a repeated time.
	require.False(t, store.Coverage(t.Context(), first.start, verifiedThrough).Recording)
	lossStart := c.step(-5 * time.Second)
	second := store.Begin(defaultPolicy())
	lossEnd := c.step(time.Second)
	second.checkpointAt(lossEnd, dns.Stats{SocketDrops: 1})

	check := func(store *Store) {
		t.Helper()
		result := store.Coverage(t.Context(), first.start, verifiedThrough)
		require.Equal(t, []Interval{
			{AfterUsec: first.start, BeforeUsec: lossStart, State: StateVerified, Reason: ReasonVerified},
			{AfterUsec: lossStart, BeforeUsec: lossEnd, State: StateUnknown, Reason: ReasonClockOverlap},
			{AfterUsec: lossEnd, BeforeUsec: verifiedThrough, State: StateVerified, Reason: ReasonVerified},
		}, result.Intervals)
		require.Equal(t, []Interval{
			{AfterUsec: lossStart, BeforeUsec: lossEnd, State: StatePartial, Reason: ReasonKnownLoss, Losses: Losses{SocketDrops: 1}},
		}, result.OverlappingLosses)
	}
	check(store)
	second.End()
	stop()
	c.step(10 * time.Second)

	restarted := storeWithJournal(dir, c, 4)
	startStore(t, restarted)
	check(restarted)
}

func TestStoreClockRollbackAtEndDowngradesPriorCoverage(t *testing.T) {
	c := newClock()
	store := storeWithJournal(testDir(t), c, 4)
	startStore(t, store)
	run := store.Begin(defaultPolicy())
	verifiedThrough := c.step(10 * time.Second)
	run.checkpointAt(verifiedThrough, dns.Stats{})
	require.Equal(t, StateVerified, store.Coverage(t.Context(), run.start, verifiedThrough).State)

	end := c.step(-3 * time.Second)
	run.End()
	result := store.Coverage(t.Context(), run.start, verifiedThrough)
	require.Equal(t, []Interval{
		{AfterUsec: run.start, BeforeUsec: end, State: StateVerified, Reason: ReasonVerified},
		{AfterUsec: end, BeforeUsec: verifiedThrough, State: StateUnknown, Reason: ReasonClockOverlap},
	}, result.Intervals)
}

func TestStoreClockOverlapDowngradesDisabledEvidenceAfterRestart(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	store := storeWithJournal(dir, c, 4)
	stop := startStore(t, store)
	run := store.Begin(defaultPolicy())
	offStart := c.step(time.Second)
	run.End()
	require.False(t, store.Coverage(t.Context(), run.start, offStart).Recording)
	offEnd := c.step(10 * time.Second)
	stop()

	rollback := c.step(-5 * time.Second)
	restarted := storeWithJournal(dir, c, 4)
	startStore(t, restarted)
	result := restarted.Coverage(t.Context(), offStart, offEnd)
	require.Equal(t, []Interval{
		{AfterUsec: offStart, BeforeUsec: rollback, State: StateDisabled, Reason: ReasonDisabled},
		{AfterUsec: rollback, BeforeUsec: offEnd, State: StateUnknown, Reason: ReasonClockOverlap},
	}, result.Intervals)
}

func TestStoreCoverageExcludesPendingWallDeadline(t *testing.T) {
	c := newClock()
	store := storeWithJournal(testDir(t), c, 4)
	startStore(t, store)
	var checkpoint func(dns.HistoryCheckpoint)
	run, err := store.BeginCapture(t.Context(), defaultPolicy(), func(sink dns.HistorySink) {
		checkpoint = sink.Checkpoint
	})
	require.NoError(t, err)
	require.NotNil(t, checkpoint)
	deadline := c.step(time.Duration(dns.QueryTimeoutUsec) * time.Microsecond)
	wall := c.step(time.Minute)
	checkpoint(dns.HistoryCheckpoint{AtUsec: wall, VerifiedThroughUsec: deadline})

	result := store.Coverage(t.Context(), run.start, wall)
	require.Equal(t, []Interval{
		{AfterUsec: run.start, BeforeUsec: deadline, State: StateVerified, Reason: ReasonVerified},
		{AfterUsec: deadline, BeforeUsec: wall, State: StateUnknown, Reason: ReasonNoCheckpoint},
	}, result.Intervals)
	require.Equal(t, deadline, store.VerifiedThrough())

	event := transaction(deadline, "late-timeout.example")
	event.StartUsec = run.start
	event.TimedOut = true
	run.Record(event)
	next := c.step(time.Second)
	checkpoint(dns.HistoryCheckpoint{AtUsec: next, VerifiedThroughUsec: next})
	result = store.Coverage(t.Context(), deadline, next)
	require.Equal(t, StatePartial, result.State)
	require.Equal(t, StateUnknown, result.Intervals[0].State)
	require.Equal(t, StateVerified, result.Intervals[1].State)
	require.Equal(t, next, store.VerifiedThrough())
	require.NotNil(t, result.Retained)
	require.EqualValues(t, 1, result.Retained.Rows)
	body, err := json.Marshal(result)
	require.NoError(t, err)
	require.NotContains(t, string(body), `"synced_rows"`)
}

func TestIdleCheckpointOnlyCoversTimeBeforeUnclaimedRun(t *testing.T) {
	c := newClock()
	store := storeWithJournal(testDir(t), c, 4)
	start := c.now().UnixMicro()
	w := worker{store: store, start: start, offSince: start}
	w.ensureWriter(true)
	t.Cleanup(func() {
		w.closeWriter()
		if w.lease != nil {
			require.NoError(t, w.lease.Unlock(ownerLockName))
		}
	})
	require.NotNil(t, w.writer)

	cut := c.step(time.Second)
	w.reconcile()
	// This run starts and stops while the worker is still handling the cut.
	runStart := c.step(time.Second)
	run := store.Begin(defaultPolicy())
	runEnd := c.step(time.Second)
	run.End()
	query := coverageQuery{after: start, before: runEnd, proof: runEnd}
	require.Equal(t, []Interval{
		{AfterUsec: start, BeforeUsec: cut, State: StateDisabled, Reason: ReasonDisabled},
		{AfterUsec: cut, BeforeUsec: runEnd, State: StateUnknown, Reason: ReasonNoCheckpoint},
	}, w.coverage(query).Intervals)
	w.idleCheckpoint()
	require.Equal(t, []Interval{
		{AfterUsec: start, BeforeUsec: cut, State: StateDisabled, Reason: ReasonDisabled},
	}, w.state.Intervals)

	w.reconcile()
	result := w.coverage(query)
	require.Equal(t, []Interval{
		{AfterUsec: start, BeforeUsec: runStart, State: StateDisabled, Reason: ReasonDisabled},
		{AfterUsec: runStart, BeforeUsec: runEnd, State: StateUnknown, Reason: ReasonNoCheckpoint},
	}, result.Intervals)
}

func TestStoreClockRollbackWhileOffDowngradesPriorCoverage(t *testing.T) {
	c := newClock()
	store := storeWithJournal(testDir(t), c, 4)
	startStore(t, store)
	run := store.Begin(defaultPolicy())
	verifiedThrough := c.step(10 * time.Second)
	run.checkpointAt(verifiedThrough, dns.Stats{})
	require.Equal(t, StateVerified, store.Coverage(t.Context(), run.start, verifiedThrough).State)

	run.End()
	stopped := store.Coverage(t.Context(), run.start, verifiedThrough)
	require.False(t, stopped.Recording)
	require.Equal(t, StateVerified, stopped.State)

	rolledBack := c.step(-3 * time.Second)
	result := store.Coverage(t.Context(), run.start, verifiedThrough)
	require.Equal(t, []Interval{
		{AfterUsec: run.start, BeforeUsec: rolledBack, State: StateVerified, Reason: ReasonVerified},
		{AfterUsec: rolledBack, BeforeUsec: verifiedThrough, State: StateUnknown, Reason: ReasonClockOverlap},
	}, result.Intervals)
}

func TestStorePendingWallDeadlinePreservesCheckpointLoss(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	store := storeWithJournal(dir, c, 4)
	stop := startStore(t, store)
	var checkpoint func(dns.HistoryCheckpoint)
	run, err := store.BeginCapture(t.Context(), defaultPolicy(), func(sink dns.HistorySink) {
		checkpoint = sink.Checkpoint
	})
	require.NoError(t, err)
	require.NotNil(t, checkpoint)
	pendingDeadline := c.step(time.Duration(dns.QueryTimeoutUsec) * time.Microsecond)
	wall := c.step(time.Minute)
	checkpoint(dns.HistoryCheckpoint{
		AtUsec: wall, VerifiedThroughUsec: pendingDeadline, Stats: dns.Stats{SocketDrops: 2},
	})

	check := func(store *Store) {
		t.Helper()
		loss := Losses{SocketDrops: 2}
		whole := store.Coverage(t.Context(), run.start, wall)
		require.Equal(t, StatePartial, whole.State)
		require.Equal(t, []Interval{
			{AfterUsec: run.start, BeforeUsec: pendingDeadline, State: StatePartial, Reason: ReasonKnownLoss,
				Losses: loss, LossAfterUsec: run.start, LossBeforeUsec: wall},
			{AfterUsec: pendingDeadline, BeforeUsec: wall, State: StateUnknown, Reason: ReasonNoCheckpoint},
		}, whole.Intervals)
		require.Empty(t, whole.OverlappingLosses)

		suffix := store.Coverage(t.Context(), pendingDeadline, pendingDeadline+1)
		require.Equal(t, StateUnknown, suffix.State)
		require.Equal(t, ReasonNoCheckpoint, suffix.Reason)
		require.Equal(t, []Interval{{AfterUsec: pendingDeadline, BeforeUsec: pendingDeadline + 1,
			State: StateUnknown, Reason: ReasonNoCheckpoint, Losses: loss, LossAfterUsec: run.start, LossBeforeUsec: wall}}, suffix.Intervals)
		require.Empty(t, suffix.OverlappingLosses)
	}
	check(store)
	stop()
	c.step(time.Second)
	restarted := storeWithJournal(dir, c, 4)
	startStore(t, restarted)
	check(restarted)
}
