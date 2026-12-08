// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
)

func TestStoreClockOverlapDoesNotClaimExactObservedBounds(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 8)
	startStore(t, s)
	start := c.now().UnixMicro()
	run := s.Begin(defaultPolicy())
	newer := c.step(time.Second)
	run.Record(transaction(newer, "first.example"))
	checkedAt := c.step(time.Second)
	run.checkpointAt(checkedAt, dns.Stats{})
	require.Equal(t, StateVerified, s.Coverage(t.Context(), start, checkedAt).State)

	older := start + 300_000
	run.Record(transaction(older, "late-deadline.example"))
	finish := c.step(time.Second)
	run.checkpointAt(finish, dns.Stats{})
	result := s.Coverage(t.Context(), start, checkedAt)
	assert.Equal(t, StatePartial, result.State)
	assert.Equal(t, ReasonIncomplete, result.Reason)
	require.Len(t, result.Intervals, 2)
	assert.Equal(t, StateVerified, result.Intervals[0].State)
	assert.Equal(t, older, result.Intervals[0].BeforeUsec)
	assert.Equal(t, StateUnknown, result.Intervals[1].State)
	assert.Equal(t, ReasonClockOverlap, result.Intervals[1].Reason)
	require.NotNil(t, result.Retained)
	assert.Equal(t, uint64(2), result.Retained.Rows)
	assert.Zero(t, result.Retained.FirstObservedUsec)
	assert.Zero(t, result.Retained.LastObservedUsec)
}

func TestStoreAgeRetentionContinuesWhileDisabledAndAfterRestart(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 8)
	stop := startStore(t, s)
	agePolicy := defaultPolicy()
	agePolicy.MaxDuration = 2 * time.Second

	start := c.now().UnixMicro()
	run := s.Begin(agePolicy)
	at := c.step(time.Microsecond)
	run.Record(transaction(at, "ages-out.example"))
	end := c.step(time.Microsecond)
	run.checkpointAt(end, dns.Stats{})
	current := s.Coverage(t.Context(), start, end)
	require.Equal(t, StateVerified, current.State)
	run.End()

	expired := func(s *Store) {
		t.Helper()
		result := s.Coverage(t.Context(), at, at+1)
		require.Equal(t, StateExpired, result.State)
		require.NotNil(t, result.Retained)
		assert.Zero(t, result.Retained.Rows)
		assert.False(t, result.Recording)
	}
	require.Eventually(t, func() bool {
		result := s.Coverage(t.Context(), at, at+1)
		return result.State == StateExpired
	}, 8*time.Second, 100*time.Millisecond)
	expired(s)
	stop()

	restarted := storeWithJournal(dir, c, 8)
	startStore(t, restarted)
	expired(restarted)
	persisted, err := readLedger(dir)
	require.NoError(t, err)
	assert.Equal(t, agePolicy, persisted.Policy)
}

func TestStoreByteRetentionPrecedesConfiguredAge(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 64)
	startStore(t, s)
	sizePolicy := defaultPolicy()
	sizePolicy.MaxSize = 8 << 20
	sizePolicy.RotationSize = 128 << 10
	sizePolicy.RotationDuration = time.Second

	start := c.now().UnixMicro()
	run := s.Begin(sizePolicy)
	first := c.step(time.Second)
	run.Record(transaction(first, "old.example"))
	firstCheckpoint := c.step(time.Microsecond)
	run.checkpointAt(firstCheckpoint, dns.Stats{})
	initial := s.Coverage(t.Context(), start, firstCheckpoint)
	require.Equal(t, StateVerified, initial.State)
	require.NotNil(t, initial.Retained)
	require.Equal(t, uint64(1), initial.Retained.Rows)

	lossAt := c.step(time.Second)
	run.Record(transaction(lossAt, "loss-window.example"))
	deadline := c.step(time.Microsecond)
	lossEnd := c.step(time.Microsecond)
	stats := dns.Stats{PendingSkips: 2}
	run.Checkpoint(dns.HistoryCheckpoint{AtUsec: lossEnd, VerifiedThroughUsec: deadline, Stats: stats})
	lossWindow := s.Coverage(t.Context(), lossAt, lossEnd)
	require.Equal(t, StatePartial, lossWindow.State)
	require.Len(t, lossWindow.Intervals, 2)
	require.EqualValues(t, 2, lossWindow.Intervals[0].Losses.PendingSkips)
	require.Equal(t, StateUnknown, lossWindow.Intervals[1].State)
	require.Equal(t, deadline, lossWindow.Intervals[1].AfterUsec)

	for i := range 12 {
		at := c.step(time.Second)
		run.Record(transaction(at, fmt.Sprintf("rotation-%d.example", i)))
	}
	last := c.now().UnixMicro()
	end := c.step(time.Microsecond)
	run.checkpointAt(end, stats)

	expired := s.Coverage(t.Context(), first, first+1)
	assert.Equal(t, StateExpired, expired.State)
	expiredLoss := s.Coverage(t.Context(), lossAt, lossEnd)
	require.Equal(t, StateExpired, expiredLoss.State)
	require.Len(t, expiredLoss.OverlappingLosses, 1)
	require.Equal(t, Losses{PendingSkips: 2}, expiredLoss.OverlappingLosses[0].Losses)
	require.Zero(t, expiredLoss.OverlappingLosses[0].PendingAfterUsec)
	current := s.Coverage(t.Context(), last, end)
	require.Equal(t, StateVerified, current.State)
	require.NotNil(t, current.Retained)
	assert.Equal(t, last, current.Retained.LastObservedUsec)
	assert.Less(t, current.Retained.Rows, uint64(14))
	assert.LessOrEqual(t, current.Retained.Bytes, sizePolicy.MaxSize)
}

func TestStoreObservedBoundsRecoverWhenSuspectFilesRotate(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 8)
	stop := startStore(t, s)
	policy := defaultPolicy()
	policy.MaxSize = 8 << 20
	policy.RotationSize = 128 << 10
	policy.RotationDuration = time.Second

	start := c.now().UnixMicro()
	run := s.Begin(policy)
	first := c.step(time.Second)
	run.Record(transaction(first, "early.example"))
	end := c.step(time.Microsecond)
	run.checkpointAt(end, dns.Stats{})
	require.Equal(t, StateVerified, s.Coverage(t.Context(), start, end).State)

	run.Record(transaction(first-1, "overlap.example"))
	suspect := c.step(time.Microsecond)
	run.checkpointAt(suspect, dns.Stats{})
	uncertain := s.Coverage(t.Context(), first-1, suspect)
	require.NotNil(t, uncertain.Retained)
	assert.Equal(t, uint64(2), uncertain.Retained.Rows)
	assert.Zero(t, uncertain.Retained.FirstObservedUsec)
	run.End()
	stop()

	restarted := storeWithJournal(dir, c, 8)
	startStore(t, restarted)
	beforeRotation := restarted.Coverage(t.Context(), first-1, suspect)
	require.NotNil(t, beforeRotation.Retained)
	assert.Zero(t, beforeRotation.Retained.FirstObservedUsec)

	c.step(time.Second)
	run = restarted.Begin(policy)
	latest := c.step(time.Second)
	run.Record(transaction(latest, "rotated.example"))
	afterRotation := c.step(time.Microsecond)
	run.checkpointAt(afterRotation, dns.Stats{})
	current := restarted.Coverage(t.Context(), latest, afterRotation)
	require.NotNil(t, current.Retained)
	assert.Equal(t, StateVerified, current.State)
	assert.Equal(t, uint64(1), current.Retained.Rows)
	assert.Equal(t, latest, current.Retained.FirstObservedUsec)
	assert.Equal(t, latest, current.Retained.LastObservedUsec)
	assert.Equal(t, StateExpired, restarted.Coverage(t.Context(), first-1, first).State)
}
