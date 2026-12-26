// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

func TestStoreClockOverlapRetainsObservedBoundsWithoutCoverage(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 8)
	startStore(t, s)
	run := s.Begin(defaultPolicy())
	start := c.afterWarmup()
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
	assert.Equal(t, StateUnknown, result.State)
	require.NotNil(t, result.Retained)
	assert.Equal(t, uint64(2), result.Retained.Rows)
	assert.Equal(t, older, result.Retained.FirstObservedUsec)
	assert.Equal(t, newer, result.Retained.LastObservedUsec)
}

func TestStoreAgeRetentionContinuesWhileDisabledAndAfterRestart(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 8)
	stop := startStore(t, s)
	agePolicy := defaultPolicy()
	agePolicy.MaxDuration = 2 * time.Second

	run := s.Begin(agePolicy)
	at := c.step(time.Microsecond)
	run.Record(transaction(at, "ages-out.example"))
	end := c.step(time.Microsecond)
	run.checkpointAt(end, dns.Stats{})
	current := s.Coverage(t.Context(), at, end)
	require.NotNil(t, current.Retained)
	require.EqualValues(t, 1, current.Retained.Rows)
	run.End()

	expired := func(s *Store) {
		t.Helper()
		result := s.Coverage(t.Context(), at, at+1)
		require.NotEqual(t, StateVerified, result.State)
		require.NotNil(t, result.Retained)
		assert.Zero(t, result.Retained.Rows)
		assert.False(t, result.Recording)
	}
	require.Eventually(t, func() bool {
		result := s.Coverage(t.Context(), at, at+1)
		return result.Retained != nil && result.Retained.Rows == 0
	}, 8*time.Second, 100*time.Millisecond)
	expired(s)
	stop()

	restarted := storeWithJournal(dir, c, 8)
	startStore(t, restarted)
	expired(restarted)
	persisted, err := readStoredPolicy(dir)
	require.NoError(t, err)
	assert.Equal(t, agePolicy, persisted.Policy)
}

func TestStoreByteRetentionPrecedesConfiguredAge(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 64)
	stop := startStore(t, s)
	policy := defaultPolicy()
	policy.MaxSize = 8 << 20
	policy.RotationSize = 128 << 10
	policy.RotationDuration = time.Second

	run := s.Begin(policy)
	first := c.afterWarmup()
	run.Record(transaction(first, "old.example"))
	firstCheckpoint := c.step(time.Microsecond)
	run.checkpointAt(firstCheckpoint, dns.Stats{})
	initial := s.Coverage(t.Context(), first, firstCheckpoint)
	require.Equal(t, StateVerified, initial.State)
	require.NotNil(t, initial.Retained)
	require.EqualValues(t, 1, initial.Retained.Rows)

	for i := range 12 {
		at := c.step(time.Second)
		run.Record(transaction(at, fmt.Sprintf("rotation-%d.example", i)))
	}
	last := c.now().UnixMicro()
	end := c.step(time.Microsecond)
	run.checkpointAt(end, dns.Stats{})
	expired := s.Coverage(t.Context(), first, first+1)
	assert.NotEqual(t, StateVerified, expired.State)
	inventory := s.Coverage(t.Context(), last, end)
	require.NotNil(t, inventory.Retained)
	assert.Equal(t, last, inventory.Retained.LastObservedUsec)
	assert.Greater(t, inventory.Retained.FirstObservedUsec, first)
	assert.Less(t, inventory.Retained.Rows, uint64(13))
	assert.LessOrEqual(t, inventory.Retained.Bytes, policy.MaxSize)

	run.End()
	stop()
	restarted := storeWithJournal(dir, c, 64)
	startStore(t, restarted)
	retained := restarted.Coverage(t.Context(), first, first+1)
	require.NotNil(t, retained.Retained)
	require.LessOrEqual(t, retained.Retained.Bytes, policy.MaxSize)
	require.Equal(t, StateUnknown, retained.State)
	persisted, err := readStoredPolicy(dir)
	require.NoError(t, err)
	require.Equal(t, policy, persisted.Policy)
}

func TestStoreEvictionAfterCaptureLoss(t *testing.T) {
	for _, tc := range []struct {
		name       string
		replaceRun bool
	}{
		{"same run", false},
		{"capture replaced during loss horizon", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newClock()
			store := storeWithJournal(testDir(t), c, 8)
			startStore(t, store)
			policy := defaultPolicy()
			policy.MaxSize = 16 << 20
			policy.RotationDuration = time.Second
			run := store.Begin(policy)

			healthy := c.afterWarmup()
			run.checkpointAt(healthy, dns.Stats{})
			dropped := c.step(time.Second)
			stats := dns.Stats{SocketDrops: 1}
			run.checkpointAt(dropped, stats)
			require.Equal(t, StatePartial, store.Coverage(t.Context(), healthy, dropped).State)

			gapStart, gapEnd := healthy, dropped
			if tc.replaceRun {
				run.End()
				run = store.Begin(policy)
				stats = dns.Stats{}
				gapStart, gapEnd = dropped, c.step(time.Microsecond)
				require.Equal(t, StateUnknown, store.Coverage(t.Context(), gapStart, gapEnd).State)
			}

			first := c.afterWarmup()
			run.Record(transaction(first, "expires.example"))
			end := c.step(time.Microsecond)
			run.checkpointAt(end, stats)
			require.Equal(t, StateVerified, store.Coverage(t.Context(), first, end).State)

			// Successive rotations evict the first row and then extend the expired interval.
			for range 3 {
				at := c.step(2 * time.Second)
				run.Record(transaction(at, "retained.example"))
				run.checkpointAt(c.step(time.Microsecond), stats)
				require.Equal(t, StateVerified, store.Coverage(t.Context(), at, at+1).State)
			}
			expired := store.Coverage(t.Context(), first, end)
			require.Equal(t, StateExpired, expired.State)
			require.Greater(t, expired.Retained.FirstObservedUsec, first)
			for _, before := range []int64{gapEnd, end} {
				result := store.Coverage(t.Context(), gapStart, before)
				require.Equal(t, StateUnknown, result.State)
				require.NotEqual(t, ReasonExpired, result.Reason)
			}
		})
	}
}

func TestStoreObservedBoundsTrackOutOfOrderRowsAndRotation(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 8)
	stop := startStore(t, s)
	policy := defaultPolicy()
	policy.MaxSize = 16 << 20
	policy.RotationSize = 128 << 10
	policy.RotationDuration = time.Second

	run := s.Begin(policy)
	first := c.afterWarmup()
	run.Record(transaction(first, "early.example"))
	end := c.step(time.Microsecond)
	run.checkpointAt(end, dns.Stats{})
	require.Equal(t, StateVerified, s.Coverage(t.Context(), first, end).State)

	run.Record(transaction(first-1, "overlap.example"))
	suspect := c.step(time.Microsecond)
	run.checkpointAt(suspect, dns.Stats{})
	uncertain := s.Coverage(t.Context(), first-1, suspect)
	require.NotNil(t, uncertain.Retained)
	assert.Equal(t, uint64(2), uncertain.Retained.Rows)
	assert.Equal(t, first-1, uncertain.Retained.FirstObservedUsec)
	assert.Equal(t, first, uncertain.Retained.LastObservedUsec)
	run.End()
	stop()

	restarted := storeWithJournal(dir, c, 8)
	startStore(t, restarted)
	beforeRotation := restarted.Coverage(t.Context(), first-1, suspect)
	require.NotNil(t, beforeRotation.Retained)
	require.EqualValues(t, 2, beforeRotation.Retained.Rows)
	assert.Equal(t, first-1, beforeRotation.Retained.FirstObservedUsec)
	assert.Equal(t, first, beforeRotation.Retained.LastObservedUsec)

	c.step(time.Second)
	policy.MaxSize = 8 << 20
	run = restarted.Begin(policy)
	latest := c.afterWarmup()
	run.Record(transaction(latest, "rotated.example"))
	afterRotation := c.step(time.Microsecond)
	run.checkpointAt(afterRotation, dns.Stats{})
	current := restarted.Coverage(t.Context(), latest, afterRotation)
	require.NotNil(t, current.Retained)
	assert.Equal(t, StateVerified, current.State)
	assert.Equal(t, uint64(1), current.Retained.Rows)
	assert.Equal(t, latest, current.Retained.FirstObservedUsec)
	assert.Equal(t, latest, current.Retained.LastObservedUsec)
	assert.NotEqual(t, StateVerified, restarted.Coverage(t.Context(), first-1, first).State)
}

func TestStoreImportsLegacyPolicyWithoutHistoricalCoverage(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	now := c.now().UnixMicro()
	old, retained := now-time.Hour.Microseconds(), now-time.Minute.Microseconds()
	policy := defaultPolicy()
	policy.MaxDuration = 30 * time.Minute
	policy.RotationDuration = time.Second
	seed, err := openTestJournal(dir)(t.Context(), defaultPolicy())
	require.NoError(t, err)
	require.NoError(t, seed.Write(transaction(old, "expired.example")))
	require.NoError(t, seed.Write(transaction(retained, "retained.example")))
	require.NoError(t, seed.Close())

	legacy := struct {
		Version   int                 `json:"version"`
		Policy    eventjournal.Policy `json:"policy"`
		Intervals []map[string]any    `json:"intervals"`
		Files     map[string]any      `json:"files"`
	}{
		Version: 2,
		Policy:  policy,
		Intervals: []map[string]any{{
			"after_usec": old, "before_usec": now, "state": "verified",
			"reason": "capture_checkpoint_synced",
		}},
		Files: map[string]any{"legacy": map[string]any{"rows": 2}},
	}
	body, err := json.Marshal(legacy)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, stateName), body, 0o600))

	store := storeWithJournal(dir, c, 8)
	startStore(t, store)
	result := store.Coverage(t.Context(), retained, retained+1)
	require.False(t, result.Recording)
	require.Equal(t, StateUnknown, result.State)
	require.NotNil(t, result.Retained)
	require.EqualValues(t, 1, result.Retained.Rows)
	require.Equal(t, retained, result.Retained.FirstObservedUsec)
	upgraded, err := readStoredPolicy(dir)
	require.NoError(t, err)
	require.Equal(t, policyVersion, upgraded.Version)
	require.Equal(t, policy, upgraded.Policy)
	saved, err := os.ReadFile(filepath.Join(dir, stateName))
	require.NoError(t, err)
	require.NotContains(t, string(saved), `"intervals"`)
	require.NotContains(t, string(saved), `"files"`)
}

func TestMissingArchiveBeforeFirstReceipt(t *testing.T) {
	c := newClock()
	s := storeWithJournal(testDir(t), c, 8)
	policy := defaultPolicy()
	policy.RotationDuration = time.Second
	w := worker{store: s}
	require.True(t, w.prepare(stateFor(s.Begin(policy))))
	require.NotNil(t, w.writer)
	defer w.lease.UnlockAll()
	defer w.closeWriter()

	// Rotate between inventories. The first file was never in the owner's
	// baseline, so file identity alone cannot detect its disappearance.
	first := c.afterWarmup()
	second := c.step(2 * time.Second)
	batch := w.applyRecord(&ownerRequest{kind: recordEvents, events: []dns.Event{
		transaction(first, "missing.example"), transaction(second, "remaining.example"),
	}})
	require.NoError(t, batch.err)
	require.Zero(t, batch.receipt.settled())
	require.NoError(t, w.writer.(interface{ Flush() error }).Flush())
	files, err := filepath.Glob(filepath.Join(s.Dir(), "*", "dns@*.journal"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.NoError(t, os.Rename(files[0], filepath.Join(t.TempDir(), "moved.journal")))

	finish := w.applyRecord(&ownerRequest{kind: recordFinish})
	require.NoError(t, finish.err)
	require.Equal(t, uint64(1), w.retained.Rows)
	require.Equal(t, uint64(2), finish.receipt.Uncertain)
	require.Zero(t, finish.receipt.Synced)
}

func TestStoreDeletionRevokesProofEvenWhenAnAppendMaintainsRows(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	store := storeWithJournal(dir, c, 8)
	startStore(t, store)
	policy := defaultPolicy()
	policy.RotationDuration = time.Second
	run := store.Begin(policy)
	first := c.afterWarmup()
	run.Record(transaction(first, "deleted.example"))
	second := c.step(2 * time.Second)
	run.Record(transaction(second, "survives.example"))
	run.checkpointAt(c.step(time.Microsecond), dns.Stats{})
	before := store.Coverage(t.Context(), first, first+1)
	require.Equal(t, StateVerified, before.State)
	require.NotNil(t, before.Retained)
	require.EqualValues(t, 2, before.Retained.Rows)

	inventory, err := sdkjournal.InspectRootRetention(dir, Source)
	require.NoError(t, err)
	var archived string
	for _, file := range inventory.Files {
		if !file.Active && file.HeadRealtime == uint64(first) {
			archived = file.Path
		}
	}
	require.NotEmpty(t, archived)
	require.NoError(t, os.Remove(archived))
	third := c.step(2 * time.Second)
	run.Record(transaction(third, "new.example"))
	run.checkpointAt(c.step(time.Microsecond), dns.Stats{})
	after := store.Coverage(t.Context(), first, first+1)
	require.NotEqual(t, StateVerified, after.State)
	require.NotNil(t, after.Retained)
	require.Equal(t, before.Retained.Rows, after.Retained.Rows)
}

func TestStoreFutureArchiveEvictionDoesNotBlockCurrentCoverage(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	now := c.now().UnixMicro()
	c.step(24 * time.Hour)
	policy := defaultPolicy()
	policy.MaxSize = 16 << 20
	policy.RotationSize = 128 << 10
	policy.RotationDuration = time.Second

	previous := storeWithJournal(dir, c, 8)
	stop := startStore(t, previous)
	run := previous.Begin(policy)
	future := c.afterWarmup()
	run.Record(transaction(future, "future.example"))
	through := c.step(time.Microsecond)
	run.checkpointAt(through, dns.Stats{})
	require.Equal(t, StateVerified, previous.Coverage(t.Context(), future, through).State)
	stop()

	c.usec.Store(now)
	store := storeWithJournal(dir, c, 8)
	startStore(t, store)
	previousCoverage := store.Coverage(t.Context(), future, through)
	require.Equal(t, StateUnknown, previousCoverage.State)
	require.NotNil(t, previousCoverage.Retained)
	require.Equal(t, future, previousCoverage.Retained.LastObservedUsec)
	run = store.Begin(policy)
	quiet := c.afterWarmup()
	first := c.step(time.Second)
	run.Record(transaction(first, "first-corrected.example"))
	confirmed := c.step(time.Microsecond)
	run.checkpointAt(confirmed, dns.Stats{})
	initial := store.Coverage(t.Context(), first, confirmed)
	require.Equal(t, StateVerified, initial.State)
	require.NotNil(t, initial.Retained)
	require.Equal(t, future, initial.Retained.LastObservedUsec)
	proof := store.Proof()
	require.Equal(t, StateVerified, store.Coverage(t.Context(), quiet, first).State)

	// Rotate populated files until the ordinary byte cap evicts the archive.
	var evictionCut int64
	for i := range 12 {
		at := c.step(2 * time.Second)
		run.Record(transaction(at, fmt.Sprintf("rotate-%d.example", i)))
		cut := c.step(time.Microsecond)
		run.checkpointAt(cut, dns.Stats{})
		result := store.Coverage(t.Context(), at, cut)
		require.NotNil(t, result.Retained)
		require.Positive(t, result.Retained.Rows)
		if result.Retained.LastObservedUsec == at {
			evictionCut = cut
			break
		}
	}
	require.Positive(t, evictionCut, "byte retention must evict the future-dated archive")
	require.Equal(t, StateUnknown, store.Coverage(t.Context(), quiet, first).State,
		"evicting a future archive does not establish that the earlier quiet interval expired")

	end := c.step(time.Second)
	run.checkpointAt(end, dns.Stats{})
	recovered := store.Coverage(t.Context(), evictionCut, end)
	require.Equal(t, StateVerified, recovered.State)
	require.NotNil(t, recovered.Retained)
	require.Positive(t, recovered.Retained.Rows)
	require.NotEqual(t, StateVerified, store.CoverageAt(t.Context(), first, confirmed, proof).State)
	require.Equal(t, StateUnknown, store.Coverage(t.Context(), future, through).State)
}
